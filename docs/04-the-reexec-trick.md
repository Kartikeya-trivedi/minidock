# 04 — The Re-exec Trick: why minidock runs `/proc/self/exe __child`

This is the strangest-looking line in the whole codebase. To start a container,
minidock runs **itself** again:

```go
cmd := exec.Command("/proc/self/exe", "__child")
```

`/proc/self/exe` is a magic symlink the Linux kernel maintains: it always points
at the executable file of the **current process**. So `/proc/self/exe` *is* the
running `minidock` binary, no matter where on disk it lives or what it's called.
Running it with the argument `__child` means "launch a fresh copy of myself, and
tell that copy to go down a special code path."

This doc explains **why** a container runtime has to do this, then walks the full
parent/child handshake in [`internal/container/run_linux.go`](../internal/container/run_linux.go)
line by line.

> **Jargon up front.** A *namespace* is a kernel feature that gives a process its
> own private view of some global resource (its own process tree, its own
> hostname, its own mounts, etc.). See [namespaces](01-namespaces.md). The trick
> in this doc is all about *when* and *how* those namespaces get created.

---

## 1. The problem: you can't just `fork()` in Go

In C, the classic recipe is:

1. Call `clone()` (a fancier `fork()`) with namespace flags.
2. In the brand-new child, do your container setup.
3. `exec()` the user's program.

That works in C because right after `fork()`/`clone()` the child is a near-exact
copy of the parent and you control exactly what it does next.

**Go cannot safely do this.** The Go runtime is *multi-threaded* from the moment
your program starts — the garbage collector, the scheduler, timers, and network
pollers all run on their own OS threads behind your back. `fork()` only copies
**the one thread that called it**. The new child wakes up with the memory of a
multi-threaded program but only a single thread alive. Any of those other
threads might have been holding a lock (e.g. the memory allocator's lock) at the
instant of the fork. The child can now deadlock the first time it tries to
allocate memory — which in Go is almost immediately. There is no safe,
general-purpose `fork()`-then-do-work pattern in pure Go.

So we need a different shape entirely.

## 2. The solution: create namespaces *at exec time*, then re-enter ourselves

Go's `os/exec` lets you ask the kernel to start a **completely new program** that
begins life **already inside fresh namespaces**. You do this with `SysProcAttr`:

```go
cmd.SysProcAttr = &syscall.SysProcAttr{
    Cloneflags: syscall.CLONE_NEWUTS | // new hostname namespace
        syscall.CLONE_NEWPID | // new PID namespace
        syscall.CLONE_NEWNS | // new mount namespace
        syscall.CLONE_NEWIPC | // new IPC namespace
        syscall.CLONE_NEWNET, // new network namespace
    Unshareflags: syscall.CLONE_NEWNS, // don't share mounts back to the host
}
```

When the child process starts via `cmd.Start()`, the kernel applies these
`Cloneflags` as part of launching it. The new process is born **inside** brand
new UTS, PID, mount, IPC, and network namespaces. There's no fork-in-Go hazard
because we never fork-and-keep-running — we hand the kernel a clean program to
launch.

But there's a catch: that "clean program" needs to be *our own setup code* (set
the hostname, pivot into the container root filesystem, mount `/proc`, then exec
the user's command). How do we get our setup code to run as that fresh process?

**We re-run our own binary.** That's the re-exec trick:

```
exec.Command("/proc/self/exe", "__child")
```

The new process is minidock again, but `argv[1] == "__child"` tells it to take
the container-setup path instead of the normal CLI path.

This is exactly the pattern `runc` uses (its `nsexec` / `libcontainer` machinery
does a more elaborate version of the same idea). minidock is the stripped-down,
readable cousin.

### The dispatch in `minidockd/main.go`

[`cmd/minidockd/main.go`](../cmd/minidockd/main.go) (the **daemon** binary) is
where the fork-in-the-road lives:

```go
func main() {
    if len(os.Args) > 1 && os.Args[1] == "__child" {
        container.Child() // we are the re-exec'd child: do container setup
        return
    }
    daemon.New().Serve() // normal path: run the daemon
}
```

- The **client** (`cmd/minidock/main.go`, just `cli.Main(...)`) sends a request to
  the daemon over HTTP. The daemon eventually calls
  `container.Spawn(spec, stdout, stderr)`.
- `Spawn` launches `/proc/self/exe __child` — and since the daemon binary is the
  one running, `/proc/self/exe` resolves to `minidockd`. That second process sees
  `argv[1] == "__child"` and calls `container.Child()`.

So the *same daemon binary* plays two roles. The `__child` argument is the switch.

> Users never type `__child` themselves. It's an internal handshake token, not a
> public command. It is deliberately ugly so nobody confuses it with a real
> subcommand.

## 3. Why a sync pipe? The ordering problem

There's a subtle race. The child is born inside its namespaces, but **cgroup
placement happens from the parent** (see [cgroups](02-cgroups.md)). The parent
must:

1. Start the child (so the child has a PID), then
2. Write that PID into `minidock/<id>/cgroup.procs` so the child is subject to
   the memory / pids / cpu limits.

If the child raced ahead and `exec`'d the user's program *before* the parent
finished step 2, the user's program would run briefly **outside** its resource
limits. We need the child to **wait** until the parent says "you're placed, go."

minidock does this with an ordinary Unix pipe used purely as a signal:

```go
syncR, syncW, _ := os.Pipe()          // read end + write end
cmd.ExtraFiles = []*os.File{syncR}     // child inherits read end as fd 3
```

`cmd.ExtraFiles` is Go's way of passing already-open file descriptors to a child.
The first entry becomes **file descriptor 3** in the child (fds 0/1/2 are
stdin/stdout/stderr). So the child can read from fd 3 to listen for the "go"
signal.

The protocol is the simplest possible:

- The parent **never writes any bytes**. It just **closes** the write end.
- The child does a blocking `read` on fd 3. A read on a pipe whose write end has
  been closed returns **EOF** (zero bytes). That EOF *is* the signal.

So "close the write end" means "release the child." No data, no format, no
parsing — just the end-of-file event.

## 4. The full handshake, end to end

Here is the choreography, drawn straight from `run_linux.go`.

### Parent: `Spawn(spec, stdout, stderr)`

```go
// 1) Create the cgroup and write the limits (memory.max, pids.max, cpu.max).
cg, _ := cgroups.New(spec.ID, spec.Resources)

// 2) Make the sync pipe; child gets the READ end as fd 3.
syncR, syncW, _ := os.Pipe()

// 3) Build the re-exec command. Spec travels as JSON in an env var.
specJSON, _ := json.Marshal(spec)
cmd := exec.Command("/proc/self/exe", "__child")
cmd.Env = append(os.Environ(), "MINIDOCK_SPEC="+string(specJSON))
cmd.ExtraFiles = []*os.File{syncR}
cmd.SysProcAttr = &syscall.SysProcAttr{
    Cloneflags:   CLONE_NEWUTS | CLONE_NEWPID | CLONE_NEWNS | CLONE_NEWIPC | CLONE_NEWNET,
    Unshareflags: CLONE_NEWNS,
}
cmd.Stdout, cmd.Stderr = stdout, stderr // the daemon passes the container's LOG FILE here

// 4) Start the child. It is now blocked reading fd 3.
cmd.Start()

// 5) Place the child in its cgroup, THEN release it.
cg.AddPid(cmd.Process.Pid)
syncW.Close() // <-- this is the "go" signal (child's fd-3 read returns EOF)

// Spawn returns here (non-blocking); the daemon's goroutine calls proc.Wait()
// to record status=stopped and the exit code.
```

Why pass the `Spec` through the **environment** (`MINIDOCK_SPEC`) instead of
command-line flags? Because the child is a *different process image* — it doesn't
share Go variables or memory with the parent. Env vars and inherited fds are the
two clean channels that survive across `exec`. minidock uses one of each: the
JSON spec rides in `MINIDOCK_SPEC`, and the "go" signal rides on fd 3.

### Child: `Child()`

```go
func Child() {
    // a) Recover the Spec the parent serialized for us.
    var spec spec.Spec
    json.Unmarshal([]byte(os.Getenv("MINIDOCK_SPEC")), &spec)

    // b) BLOCK until the parent closes the write end of the sync pipe.
    sync := os.NewFile(3, "sync")
    io.ReadAll(sync) // returns at EOF -> "you are placed in the cgroup, go"

    // c) Now we're inside our namespaces AND inside our cgroup. Set things up.
    syscall.Sethostname([]byte(spec.Hostname))
    network.SetupLoopback()       // bring "lo" up (best effort)
    pivotInto(spec.RootfsPath)    // make the container's rootfs our "/"
    syscall.Mount("proc", "/proc", "proc", 0, "") // a private /proc for this PID ns

    // d) REPLACE ourselves with the user's program.
    syscall.Exec(argv0, argv, os.Environ())
}
```

Step (d) is the punchline. `syscall.Exec` is not "start a new process" — it is
the raw `execve(2)`. It **overwrites the current process image** with the user's
program (`/bin/sh`, say). The PID does not change. So:

- The child was minidock running `Child()`.
- After `syscall.Exec`, that same PID is now `/bin/sh`.
- Because we're in a fresh PID namespace, that PID is **1** inside the container.

**minidock the runtime literally disappears from inside the container.** There is
no supervisor process lurking in the container's process tree — `ps -ef` inside
the container shows `/bin/sh` as PID 1 and nothing of minidock. That's not a
trick of hiding; the bytes of minidock were genuinely replaced by the bytes of
the user's program. (The *parent* minidock is still alive back on the host,
sitting in `cmd.Wait()`.)

### `pivotInto` in one breath

`pivotInto(newroot)` swaps what the process sees as `/`:

```go
mount("", "/", MS_REC|MS_PRIVATE)         // don't leak mounts back to the host
bind-mount newroot onto itself             // pivot_root needs a real mount point
mkdir newroot/.oldroot
syscall.PivotRoot(newroot, newroot/.oldroot) // newroot becomes "/", old "/" -> .oldroot
chdir("/")
unmount("/.oldroot", MNT_DETACH)           // detach the host's old root
remove("/.oldroot")
```

`pivot_root(2)` is covered in depth in [filesystem & rootfs / OverlayFS](03-filesystem-and-images.md)
— here it's just one of the setup steps the child performs after it's released.

## 5. Parent | Child timeline (ASCII)

Time flows downward. The `====` line is the moment the parent closes `syncW`.

```
   PARENT (host process)                 CHILD (/proc/self/exe __child)
   ─────────────────────                 ──────────────────────────────
   cgroups.New(id, res)
   os.Pipe()  -> syncR, syncW
   exec.Command(... "__child")
   set Cloneflags, ExtraFiles=[syncR]
   set MINIDOCK_SPEC env
        │
   cmd.Start() ───────────────────────►  process is BORN already inside
        │                                 new UTS/PID/MNT/IPC/NET namespaces
   store: status=running, pid             │
        │                                 json.Unmarshal(MINIDOCK_SPEC)
        │                                 read(fd 3) ... BLOCKS  (waiting)
   cg.AddPid(pid)                          │            (still blocked)
        │                                  │            (still blocked)
   syncW.Close()  ===== GO SIGNAL =====►  read(fd 3) returns EOF -> unblocked
        │                                 Sethostname(spec.Hostname)
        │                                 SetupLoopback()
        │                                 pivotInto(rootfs)
        │                                 mount /proc
   cmd.Wait() ... BLOCKS                  syscall.Exec(user cmd)
        │                                 ── child image REPLACED ──
        │                                 now running /bin/sh as PID 1
        │                                 (minidock is gone from container)
        │                                       │
        │ ◄──────── process exits ──────────────┘
   store: status=stopped, exitCode
```

Notice the two processes are **never both doing work at the same time** during
setup. The pipe enforces a strict baton pass: parent sets up the cgroup, then the
child sets up the namespaces' contents, then the user's program takes over.

## 6. Why this is the "right" design

- **No fork-in-Go hazard.** We never fork and keep running Go code in the child.
  The kernel launches a fresh, clean program image for us via `Cloneflags`.
- **One binary, two roles.** No separate helper executable to ship or find; the
  `__child` argument dispatches inside the same `main.go`.
- **Clean cross-`exec` channels.** Spec via `MINIDOCK_SPEC` env, "go" signal via
  inherited fd 3 — both survive `exec`, neither needs shared memory.
- **The runtime vanishes.** `syscall.Exec` means PID 1 in the container is the
  user's program, exactly like a real container. No babysitter process inside.

This is the same conceptual shape `runc` uses; minidock just makes every step
visible and short enough to read in one sitting.

---

## Try it yourself

These need Linux. On Windows, build the CLI normally, then do the runs in **WSL2**
as **root** (`sudo`). See the [README](../README.md) golden path. If you haven't
imported a rootfs yet:

```bash
sudo ./bin/minidock import alpine-minirootfs-*.tar.gz alpine:latest
```

**1. Prove the runtime disappears.** Run a shell and inspect PID 1:

```bash
sudo ./bin/minidock run --hostname demo alpine:latest /bin/sh
# inside the container:
ps -ef        # PID 1 is /bin/sh (or your cmd), NOT minidock
hostname      # prints "demo" — the CLONE_NEWUTS namespace at work
```

**2. Watch the host side at the same time.** In another WSL2 terminal while the
container is running:

```bash
ps -ef | grep minidock   # the PARENT minidock is alive on the host, in cmd.Wait()
```

So minidock is *outside* the container (parent) but *absent inside* it (the child
became `/bin/sh`). That's the whole point of `syscall.Exec`.

## Exercises

1. **Watch the ordering.** Add `log.Println(...)` lines in `run_linux.go`: in the
   parent right before `syncW.Close()`, and in `Child()` right before and right
   after the `read(fd 3)` (the `io.ReadAll(sync)` call). Run a container and
   confirm the child's "after read" log *always* appears **after** the parent's
   "closing pipe" log. Then comment out `syncW.Close()` entirely and observe the
   container hang forever — that proves the pipe really is the release signal.

2. **Host PID vs namespaced PID.** Make the child report both PIDs. Inside
   `Child()`, before the final `syscall.Exec`, print `os.Getpid()` — but note
   that *inside the new PID namespace* this returns **1**. To see the **host**
   PID of the same process, read it in the parent: it's `cmd.Process.Pid`. Log
   both and confirm they differ (e.g. host PID 48213, namespaced PID 1). Bonus:
   the parent already saves `cmd.Process.Pid` into the state record via the
   [state store](../internal/state/state.go) — check it with
   `minidock ps` while the container runs.

3. **Trace the env handoff.** Temporarily add a `CMD ["printenv"]`-style run
   (just `minidock run alpine:latest /bin/sh -c 'echo $MINIDOCK_SPEC'`) and
   confirm the child really did inherit the JSON spec the parent set. Then ask
   yourself: why does the *user's* program still see `MINIDOCK_SPEC`? (Hint: the
   child passes `os.Environ()` to `syscall.Exec`. As an exercise, strip
   `MINIDOCK_SPEC` from the env before exec so it doesn't leak into the
   container.)

## Further reading

- `clone(2)` — the syscall behind `Cloneflags`; read the `CLONE_NEW*` flag list.
- `execve(2)` — what `syscall.Exec` actually does (replace the process image).
- `pivot_root(2)` — the root-swap used in `pivotInto`.
- Liz Rice, *"Containers From Scratch"* (talk + code) — the canonical live-coded
  walkthrough of exactly this re-exec + namespaces pattern in Go.
- "Namespaces in Go" articles and the Go `os/exec` `SysProcAttr` documentation.
- `runc`'s `libcontainer` **`nsexec`** (the C bootstrap in `nsexec.c`) — the
  production-grade version of minidock's `__child` re-exec.

---

Next: [05 — Networking](05-networking.md) (the empty network namespace, and how
to give containers real connectivity) · Back to [docs index](../README.md) ·
Project [architecture](../ARCHITECTURE.md) · [TODO](../TODO.md)
