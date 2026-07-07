# 09 - Supervision and Lifecycle

This is a deep dive into what happens *after* you ask minidock to run a
container: how the daemon tracks each container's state, how it watches a
detached container until it exits, and how `stop`, `kill`, `logs`, and `exec`
fit together.

If you have not yet read [08 - Daemon and API](08-daemon-and-api.md), start
there. It explains the two binaries (`minidock` the client, `minidockd` the
daemon) and the REST API. This file assumes you know that the daemon *owns* all
containers and serves the API.

A bit of vocabulary up front:

- **Daemon** = the long-running engine process, `minidockd`. It is "the
  supervisor" in this document.
- **PID 1** = the very first process inside a container. Because of the PID
  namespace, the user's command *becomes* PID 1 inside the container (see
  [01 - Namespaces](01-namespaces.md)).
- **Detached** = running in the background (`run -d`). The opposite is
  **foreground**, where the client stays attached and streams output.

---

## 1. Container states

A minidock container is always in exactly one of three states, stored in its
`state.json`:

- `created` - the container directory and metadata exist, but nothing is
  running yet.
- `running` - PID 1 is alive; the daemon has a process and a watcher for it.
- `stopped` - PID 1 has exited (on its own, or because we signalled it). The
  exit code is recorded.

The state lives in the `state.Container` struct, which carries `id`, `name`,
`image`, `cmd`, `hostname`, `env`, `resources`, `pid`, `status`, `exit_code`,
and `created_at`.

Here is the full state-transition diagram. The arrows are the API calls (and
the natural "process exits" event) that move a container between states:

```
                 create
                   |
                   v
              +---------+
              | created |
              +---------+
                   |
                 start
                   |
                   v
              +---------+   process exits on its own
              | running | -----------------------------+
              +---------+                               |
                 |   ^                                  |
            stop |   | start (again, after it stopped)  |
          or kill|   |                                  |
                 v   |                                  |
              +---------+ <-----------------------------+
              | stopped |
              +---------+
                   |
                  rm   (only allowed when NOT running)
                   |
                   v
              (gone: directory removed)
```

Three things to notice:

1. `created` and `stopped` can both be **started**. A stopped container is not
   dead; it can run again (a fresh `rootfs/upper` and a new PID 1).
2. A `running` container reaches `stopped` either because PID 1 exited by
   itself (e.g. a `sleep 5` finished) **or** because you ran `stop`/`kill`.
3. `rm` only works on a non-running container - the daemon refuses to remove
   one that is still running.

---

## 2. create vs start (and why Spawn is non-blocking)

Docker separates `create` from `start`, and so does minidock. Two API calls,
two distinct moments:

- `POST /containers/create` writes the metadata and returns an `id`. Nothing
  is executed. The container is now `created`.
- `POST /containers/{id}/start` actually launches PID 1. The container becomes
  `running`.

Why split them? Because it lets you prepare a container (give it a name, env,
resource limits) and decide *later* when to actually run it. The CLI's
foreground `run` simply does both back to back: create, then start.

### Spawn returns immediately

The key design choice in the runtime is that `container.Spawn(...)` is
**non-blocking**. It does *not* wait for the container to finish. It returns a
`*container.Process` the moment PID 1 is up and running.

Look at what `Spawn` does (in `internal/container/run_linux.go`):

1. `cgroups.New` - create the cgroup for resource limits (see
   [02 - Cgroups](02-cgroups.md)).
2. `os.Pipe` - make a sync pipe; the child receives the read end as **fd 3**
   via `ExtraFiles`.
3. `exec.Command("/proc/self/exe", "__child")` - re-exec ourselves with the
   hidden `__child` argument (the re-exec trick, see
   [04 - The re-exec trick](04-the-reexec-trick.md)).
4. Pass the spec to the child as JSON in the env var `MINIDOCK_SPEC`.
5. Set `SysProcAttr.Cloneflags` to
   `CLONE_NEWUTS | CLONE_NEWPID | CLONE_NEWNS | CLONE_NEWIPC | CLONE_NEWNET`
   (new UTS, PID, mount, IPC, and network namespaces),
   `Unshareflags = CLONE_NEWNS`, and `Setsid: true` so the child detaches from
   the daemon's session.
6. `Start()` the child, then `cg.AddPid(pid)` to put it in the cgroup, then
   close the write end of the sync pipe to release the child.

That last step is the handshake: the child blocks reading fd 3 until it sees
EOF. The daemon closes the write end only *after* the cgroup is set up, so the
child cannot start its real work until limits are in place. Once released, the
child sets the hostname, sets up loopback, `pivot_root`s into the rootfs,
mounts `/proc`, and `syscall.Exec`s the user command - **becoming PID 1**.

After `Start()` returns and the pipe is closed, `Spawn` is done. The daemon now
holds a `*Process` that is alive but unattended. Supervision is a *separate*
concern, handled next.

> Why non-blocking? Because the daemon serves many containers from one process.
> If `Spawn` blocked until the container exited, a single `start` request would
> tie up the handler forever. Instead the daemon launches the container, returns
> the HTTP response, and watches the process in the background.

---

## 3. The supervisor: the running map and the watcher goroutine

The daemon keeps an in-memory table of every container it is currently
watching. From `internal/daemon/daemon.go`:

```go
type Daemon struct {
    images  *image.Store
    state   *state.Store
    mu      sync.Mutex
    running map[string]*managed
}

type managed struct {
    proc    *container.Process
    cleanup func() error
    done    chan struct{}
}
```

- `running` maps a container id to its live process handle.
- `mu` is the mutex that guards `running` (many HTTP handlers can touch it at
  once, so every access takes the lock).
- `managed.proc` is the `*container.Process` from `Spawn`.
- `managed.cleanup` undoes the rootfs mounts when the container ends.
- `managed.done` is a channel that gets **closed** when the watcher has fully
  finished tidying up - other code waits on it (see stop, below).

### Walking `startContainer(id)`

Here is the full code path for starting a container, in order:

1. Load the container's state. It must be `created` or `stopped` - you cannot
   start something already running.
2. `images.Get` - look up the image and gather its layer directories.
3. `storage.PrepareRootfs(layerDirs, id)` - stack the layers into a merged
   OverlayFS rootfs (see
   [03 - Filesystem and Images](03-filesystem-and-images.md)).
4. `os.Create(paths.ContainerLog(id))` - open `container.log` for this run.
5. Build the `spec.Spec` (command, hostname, env, resources, rootfs path).
6. `container.Spawn(spec, logf, logf)` - launch PID 1, sending both stdout and
   stderr into the log file. Returns immediately (see section 2).
7. Save state as `running` and record the `pid`.
8. Store a `managed{proc, cleanup, done}` in the `running` map under the lock.
9. **Launch a watcher goroutine.**

The watcher goroutine is the heart of supervision. It does this:

```
code := proc.Wait()   // blocks until PID 1 exits; also removes the cgroup
close the log file
cleanup()             // unmount the overlay rootfs
set state = stopped, exit_code = code, pid = 0
delete this id from the running map (under the lock)
close(done)           // signal anyone waiting that we are finished
```

`proc.Wait()` is the blocking counterpart to the non-blocking `Spawn`. It waits
for the process, removes its cgroup, and returns the exit code. Because it runs
in its own goroutine, the daemon's API stays responsive the whole time.

So the lifecycle of one detached container is:

```
HTTP handler: startContainer ----> Spawn (returns now)
                  |                     |
                  |                     v
                  |              [ container PID 1 running ]
                  |                     |
                  +--> goroutine: proc.Wait() blocks here ...
                                        |
                          PID 1 exits   |
                                        v
                          record stopped + exit_code, cleanup, close(done)
```

---

## 4. Detached vs foreground run

The same two API calls (create + start) power both modes. The difference is
entirely on the **client** side.

**Detached (`run -d`):** the client creates the container, starts it, prints
the id, and exits. The daemon's watcher keeps running in the background. You
get your shell prompt back instantly.

**Foreground (`run`, no `-d`):** the client creates and starts the container,
then **attaches the log stream** (`GET /containers/{id}/logs?follow=1`) and
prints output as it arrives. When the container stops, the stream ends and the
client exits with the **container's own exit code**. This is what makes
`minidock run busybox echo hi` feel like running a normal command.

> No `-it` yet. minidock has no interactive stdin or TTY attach. You can stream
> *output*, but you cannot type *into* a container. Interactive mode is on the
> roadmap as **E4** in [../TODO.md](../TODO.md).

---

## 5. Logs

Every container's stdout and stderr are captured to a single file,
`container.log`, inside its directory. Recall from `startContainer` that
`Spawn` is handed `logf` for *both* stdout and stderr - so the log is the
merged output of PID 1.

The logs API is `GET /containers/{id}/logs`. With `?follow=1` it tails the file
the way `tail -f` does: it streams existing content, then keeps sending new
bytes as they are written, **following until the container leaves the running
map**. Once the watcher goroutine deletes the id from `running`, the daemon
knows no more output is coming and the stream ends.

This is exactly how the foreground client gets live output and a clean exit:
the follow stream closes precisely when the container stops.

### Why exec output is separate

The `exec` endpoint does **not** write to `container.log`. An `exec`'d command
is a *side* process you ran inside an existing container; its output is streamed
straight back to *that* request's response body (octet-stream), not mixed into
the container's main log. Keeping them separate means `logs` always shows the
container's real PID-1 output, uncluttered by ad-hoc `exec` commands.

---

## 6. Stopping: SIGTERM, then SIGKILL

`POST /containers/{id}/stop` takes a `StopRequest{timeout_seconds}` (a grace
period). The daemon's `stopContainer(id, grace)` does the polite-then-forceful
dance:

1. `Signal(SIGTERM)` - ask PID 1 to shut down cleanly.
2. Wait for `<-done` (the watcher finished) **or** for the grace period to
   elapse.
3. If grace runs out first, `Signal(SIGKILL)` - force it - then wait `<-done`.

If the container is not running, `stop` is a no-op. The `<-done` wait is why
`managed.done` exists: `stop` blocks until the watcher goroutine has recorded
the stopped state and cleaned up, so the call only returns when the container is
truly down.

### Why signalling PID 1 brings down the *whole* container

This is the magic of the PID namespace. Inside the container, the user's
command is PID 1 - the init process of that namespace. In Linux, when the init
process of a PID namespace dies, the **entire namespace is torn down** and every
remaining process in it is killed. So we never have to hunt down child
processes one by one: signal PID 1, and the kernel cleans up the rest. (More on
PID namespaces in [01 - Namespaces](01-namespaces.md).)

### kill and the signal limitation

`POST /containers/{id}/kill` takes a `KillRequest{signal}` and sends an
arbitrary signal *now*, with no grace period. But there is an honest limit:
`parseSignal` understands only **KILL**, **INT**, and **TERM**. These three are
cross-platform, which keeps the code portable. Richer signal support is a
**TODO** noted in the source.

---

## 7. exec: entering a running container

`POST /containers/{id}/exec` takes an `ExecRequest{cmd}` and runs a command
*inside* the container's namespaces, returning its output as an octet-stream.

Under the hood (`internal/container/exec_linux.go`), the `exec` handler calls
`container.Exec(proc.Pid(), cmd, w, w)`, which shells out to:

```
nsenter -t <pid> -m -u -i -n -p -- <cmd>
```

`nsenter` is a standard Linux tool that joins another process's namespaces. The
flags select which namespaces of PID 1 to enter: `-m` mount, `-u` UTS,
`-i` IPC, `-n` network, `-p` PID. The command then runs as if it were inside
the container.

Two honest TODOs here:

- **No native setns.** Doing this with raw `setns(2)` syscalls in Go (instead
  of shelling to `nsenter`) is a TODO. The current approach depends on
  `nsenter` being present on the host.
- **Exit code not propagated.** The exit code of the `exec`'d command is **not**
  sent back to the client. You get its output, but not its status. This is a
  known TODO.

---

## 8. The honest limitation: in-process supervision

Here is the most important caveat in minidock, stated plainly:

> **Supervision is in-process.** The watcher goroutines live inside `minidockd`.
> If the daemon dies, the containers it was watching die with it.

There is no separate babysitter process per container, so a crash or restart of
the daemon takes the running containers down too. The daemon also loses its
`running` map (it is in memory), so on the next start it cannot reattach to any
process that *did* somehow survive.

### reconcile() on restart

To keep state honest after a restart, `New()` runs `reconcile()`. It scans all
saved state and marks anything still recorded as `running` as `stopped` -
because a fresh daemon no longer owns those processes. Without this, you would
see ghost "running" containers that are not actually alive. `reconcile` makes
the recorded state match reality: nothing is running until the new daemon starts
it.

### The fix: a per-container shim

The real fix is **Engine roadmap E5**: a small per-container **shim** process
that supervises one container and stays alive independently of the daemon. With
a shim, the container's parent is the shim, not `minidockd`; the daemon could
crash and restart, then *reattach* by talking to the surviving shims. This is
how real engines (e.g. containerd's `shim`) decouple container lifetime from the
manager. It is not built yet - see [../TODO.md](../TODO.md) and
[../ARCHITECTURE.md](../ARCHITECTURE.md).

### rm refuses a running container

One more lifecycle rule worth repeating: `POST /containers/{id}/remove` refuses
to delete a container that is still running. Stop it first. This prevents you
from yanking the rootfs and state out from under a live PID 1.

---

## Try it yourself

> Reminder for Windows users: building both binaries works everywhere, but
> *running* a container needs Linux (use WSL2), and the daemon needs root
> (`sudo`). See [../README.md](../README.md) for setup. Start `minidockd` in
> one terminal and run these in another.

1. **Run a detached sleeper** and capture its id:

   ```sh
   minidock run -d --name sleeper busybox sleep 60
   ```

2. **List it** - you should see it `running`:

   ```sh
   minidock ps
   ```

3. **Follow its logs** (Ctrl-C to detach the stream; the container keeps
   running):

   ```sh
   minidock logs -f sleeper
   ```

4. **Exec into it** and inspect its process table - notice your `sleep` is
   PID 1 inside:

   ```sh
   minidock exec sleeper ps -ef
   ```

5. **Stop it** with a 5-second grace period, then list again - now `stopped`
   with an exit code:

   ```sh
   minidock stop -t 5 sleeper
   minidock ps
   ```

6. **Watch reconcile in action.** Start another `-d` container, then
   `kill -9` the `minidockd` process. Restart the daemon and run `minidock ps`:
   the container that was `running` now shows `stopped`. That is `reconcile()`
   making state honest after the daemon lost its in-process watcher.

---

## Exercises

1. **Restart policy.** Add an `always` restart policy: when the watcher
   goroutine records a non-zero exit, have it call `startContainer` again
   instead of just leaving the container `stopped`. Where in the goroutine does
   that belong, and how do you avoid a tight crash loop?

2. **Propagate the exec exit code.** Right now `exec` discards the command's
   status. Capture the exit code from `container.Exec` and return it to the
   client (you will need to decide how to encode it alongside the octet-stream
   output).

3. **Build the shim (E5).** Sketch a per-container shim: a tiny process that is
   the container's real parent, holds the cgroup, and exposes a way for a
   restarted daemon to reattach. What would the daemon's `New()` /
   `reconcile()` do differently if shims existed?

---

## Further reading

[08 - Daemon and API](08-daemon-and-api.md) ·
[04 - The re-exec trick](04-the-reexec-trick.md) ·
[01 - Namespaces](01-namespaces.md) ·
[02 - Cgroups](02-cgroups.md) ·
[../ARCHITECTURE.md](../ARCHITECTURE.md) ·
[../TODO.md](../TODO.md) ·
[../README.md](../README.md)
