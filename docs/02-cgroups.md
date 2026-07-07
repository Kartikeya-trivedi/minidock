# 02 — cgroups: limiting what a container can USE

In [namespaces](01-namespaces.md) you learned how minidock changes what a
process can **see** — its own hostname, its own PID 1, its own filesystem root.
But seeing a private world is not the same as being *limited* in that world. A
process inside a fresh namespace can still:

- fork a million children until the host runs out of process slots,
- allocate gigabytes of RAM until the host's memory is exhausted,
- spin all CPU cores at 100% forever.

Namespaces don't stop any of that, because namespaces are about **visibility and
identity**, not **resource accounting**. That second job belongs to a completely
separate kernel feature: **control groups**, or **cgroups**.

> **The one-sentence summary:**
> Namespaces limit what you **SEE**. cgroups limit what you **USE**.

This doc is a deep dive on **cgroups v2** — the modern "unified" version — and a
walkthrough of how minidock uses it in
[`internal/cgroups/cgroups_linux.go`](../internal/cgroups/cgroups_linux.go).

> **Reminder (Windows readers):** the CLI builds and runs on Windows, but cgroups
> are a *Linux kernel* feature. The Windows build ships a `//go:build !linux`
> stub that does nothing. To actually apply limits you must run inside **WSL2**,
> as **root** (`sudo`). See the [README](../README.md) for setup.

---

## 1. A cgroup IS a directory

A **control group** (cgroup) is a named collection of processes that the kernel
accounts and limits *together*. The genius of the design is the interface: you
don't call a special API to create one. You just make a **directory**.

cgroups v2 exposes itself as a single filesystem mounted at `/sys/fs/cgroup`.
This is called the **unified hierarchy** — "unified" because all the different
resource *controllers* (cpu, memory, pids, io, ...) live in one tree, instead of
the tangle of separate mount points that cgroups v1 used.

The rules are beautifully simple:

- **A cgroup is a directory** somewhere under `/sys/fs/cgroup`.
- **You create one with `mkdir`** and destroy it with `rmdir`.
- **You set a limit by writing a number to a file** inside that directory
  (e.g. write `16777216` to `memory.max`).
- **You add a process by writing its PID** to the directory's `cgroup.procs`
  file. The process *moves* into that cgroup; a process is always in exactly one.
- **Limits nest.** A child directory cannot exceed limits set on its parent.

```
/sys/fs/cgroup/                 <- root of the unified hierarchy
├── cgroup.subtree_control      <- which controllers children may use
├── cgroup.procs                <- PIDs currently in the root cgroup
├── memory.max                  <- (control files appear once a controller is on)
├── ...
└── minidock/                   <- a cgroup we created (just a mkdir!)
    ├── cgroup.subtree_control
    └── <container-id>/         <- one cgroup per container
        ├── cgroup.procs        <- write the container's PID here
        ├── memory.max          <- "16777216"   (16 MiB)
        ├── memory.current      <- read-only: bytes in use right now
        ├── pids.max            <- "50"
        └── cpu.max             <- "50000 100000"  (half a core)
```

That `minidock/<container-id>/` directory *is* the container's resource sandbox.
Nothing magic — files and folders.

---

## 2. Controllers and the delegation gotcha

Each resource type is managed by a **controller**. minidock cares about three:

| Controller | What it limits      | The file we write |
|------------|---------------------|-------------------|
| `memory`   | RAM usage           | `memory.max`      |
| `pids`     | number of processes | `pids.max`        |
| `cpu`      | CPU time            | `cpu.max`         |

Here's the part that trips everyone up the first time. A controller is **not
automatically available** to child cgroups. A parent must explicitly *delegate*
each controller down to its children by writing to a file called
**`cgroup.subtree_control`**.

The syntax is a list of `+name` / `-name` tokens:

```
echo "+cpu +memory +pids" > /sys/fs/cgroup/cgroup.subtree_control
```

After that, and only after that, the files `memory.max`, `pids.max`, and
`cpu.max` will *appear* inside child directories. If you `mkdir` a cgroup and the
limit files aren't there, the cause is almost always that the parent never
delegated the controller. This is **controller delegation**, and forgetting it is
the classic "why is there no `memory.max` file?" beginner trap.

> **The no-internal-process rule:** in v2 a cgroup that has child cgroups (a
> "domain controller" parent) generally must not hold processes of its own. That's
> why minidock keeps the *containers* one level down in
> `minidock/<id>/` and leaves `minidock/` itself as a pure parent.

---

## 3. Walking through `cgroups_linux.go`

minidock's cgroup logic lives in one small file. Conceptually it offers three
operations:

```go
New(id string, r spec.Resources) (*CGroup, error)  // create + apply limits
(*CGroup).AddPid(pid int) error                     // move a process in
(*CGroup).Remove() error                            // tear it down
```

Let's follow each one.

### `New(id, Resources)` — create and configure

`Resources` comes from [`internal/spec/spec.go`](../internal/spec/spec.go):

```go
type Resources struct {
    MemoryBytes int64  // --memory  (e.g. 64m -> 67108864)
    CPUMax      string // --cpus    (e.g. 0.5 -> "50000 100000")
    PidsMax     int64  // --pids    (e.g. 50)
}
```

`New` does, in order:

**1. Delegate the controllers to the subtree.** It writes the magic string to the
*root's* `cgroup.subtree_control` so that children may use them:

```
+cpu +memory +pids   ->  /sys/fs/cgroup/cgroup.subtree_control
```

**2. Create the container's directory.** A plain `mkdir` of `minidock/<id>` under
`/sys/fs/cgroup`. (The intermediate `minidock/` parent is created too, and gets
its own `subtree_control` so it can pass the controllers one more level down.)

**3. Write the limit files**, but only for limits the user actually set:

- **`memory.max`** — the hard memory ceiling, in **bytes**. If a process in this
  cgroup tries to use more than this, the kernel's OOM (out-of-memory) killer
  terminates it. minidock writes `MemoryBytes` here.

- **`pids.max`** — the maximum number of processes (tasks) allowed in the cgroup.
  Hit the cap and the next `fork()`/`clone()` fails with `EAGAIN`. minidock
  writes `PidsMax` here.

- **`cpu.max`** — CPU bandwidth, written as **`"<quota> <period>"`**: the cgroup
  may use `quota` microseconds of CPU time per `period` microseconds of wall
  clock. See the next section for how `--cpus` becomes this string.

### `AddPid(pid)` — move a process into the cgroup

```go
// conceptually:
write("/sys/fs/cgroup/minidock/<id>/cgroup.procs", strconv.Itoa(pid))
```

Writing a PID to `cgroup.procs` **moves** that process (and is the moment its
resource accounting begins under our limits). The *timing* of this call is
critical — see §5.

### `Remove()` — tear it down

`Remove` does an `rmdir` of the container's directory. The catch: **`rmdir` only
succeeds on an empty cgroup** — one with no live processes in it. minidock removes
the cgroup *after* the container's process has exited, so the directory is empty
and the `rmdir` succeeds.

---

## 4. How `--cpus` maps to `cpu.max`

CPU limits in v2 are expressed as a **quota over a period**, both in
microseconds. The default period is `100000` µs = 100 ms.

The CLI flag `--cpus` (defined in
[`internal/cli/commands.go`](../internal/cli/commands.go)) is a friendlier "number
of cores" value. minidock converts it like this:

```
quota  = cpus * 100000
period = 100000
cpu.max = "<quota> <period>"
```

| `--cpus` | meaning            | `cpu.max`        |
|----------|--------------------|------------------|
| `0.5`    | half of one core   | `50000 100000`   |
| `1`      | one full core      | `100000 100000`  |
| `2`      | two cores' worth   | `200000 100000`  |

So `--cpus 0.5` says "you may run for 50 ms of CPU time out of every 100 ms of
real time" — i.e. throttle to half a core. The quota can exceed one period (e.g.
`200000 100000`) to grant more than a single core's worth of time.

---

## 5. The sync-pipe timing: limits BEFORE the workload

Here is a subtle but essential ordering problem, and minidock solves it with a
**synchronization pipe**.

When the daemon launches a container, `container.Spawn` (in
[`internal/container/run_linux.go`](../internal/container/run_linux.go))
re-executes itself as a child in new namespaces. But there's a race: we must put
the child **into the cgroup before it starts running the user's program**.
Otherwise a memory-hungry or fork-bombing workload could blow past our limits in
the split second before it's accounted.

The dance goes like this:

```
PARENT (Spawn, called by the daemon)  CHILD (Child, the re-exec)
------------------------------------  --------------------------
cgroups.New(...)  apply limits
os.Pipe()  -> read end to child
cmd.Start()                           starts, then BLOCKS reading fd 3
save state, get child's PID
cg.AddPid(pid)   <-- child is now
                     inside the cgroup
close(write end) ----- EOF ------->   read returns EOF: "go!"
                                      Sethostname, pivot_root, mount /proc
                                      syscall.Exec(user command)  <- workload
cmd.Wait()                            ...runs under the limits...
```

The child is handed the **read end of a pipe as file descriptor 3** (via
`cmd.ExtraFiles`). On startup the child immediately tries to read fd 3 and
**blocks** — it can do nothing until data arrives. Meanwhile the parent calls
`cg.AddPid(pid)` to drop the child into the cgroup, and only *then* **closes the
write end**. The close produces an **EOF** on the child's read, which is the
parent's "go" signal. Now — and only now, safely inside the cgroup — does the
child `pivot_root` and `exec` the real workload.

> Result: by the time `/bin/sh` (or whatever the user asked for) actually starts,
> it is already living under `memory.max`, `pids.max`, and `cpu.max`.

The full re-exec mechanism (`/proc/self/exe`, `__child`, `cmd.ExtraFiles`,
`MINIDOCK_SPEC`) is covered in [the re-exec trick](04-the-reexec-trick.md).

---

## 6. Why this needs root

Creating and configuring cgroups writes into `/sys/fs/cgroup`, which is owned by
root. Unless your system has set up **cgroup delegation** to an unprivileged user
(systemd can do this, but minidock doesn't assume it), you need **root** to:

- write to `cgroup.subtree_control`,
- `mkdir` the `minidock/<id>` directory,
- write the limit files,
- write to `cgroup.procs`.

That's why every container-creating command in the golden path is prefixed with
`sudo`. Rootless operation via **user namespaces** is a deliberate
[TODO](../TODO.md) — see the headline TODO list.

---

## 7. v1 vs v2, and how to check which you have

minidock targets **cgroups v2** exclusively. Most modern Linux distributions
(and current WSL2 kernels) default to v2's unified hierarchy, but some older
setups still run **v1** (also called "legacy"), where each controller has its own
separate mount and the file names differ.

Check what your `/sys/fs/cgroup` is with `stat`:

```bash
stat -fc %T /sys/fs/cgroup
```

- `cgroup2fs` → **v2** (unified). minidock is happy.
- `tmpfs` → **v1** (legacy). The control files minidock expects won't be where it
  looks; you'd need to boot the kernel with `systemd.unified_cgroup_hierarchy=1`
  (or your distro's equivalent) to switch to v2.

---

## 8. Demonstrations

Run these inside **WSL2**, as **root**, after importing an Alpine image (see the
[README](../README.md) golden path). Each one proves a different limit is real.

### a) Contain a fork bomb with `--pids`

Start a shell capped at 30 processes:

```bash
sudo ./bin/minidock run --pids 30 alpine:latest /bin/sh
```

Inside the container, unleash a classic shell fork bomb:

```sh
:(){ :|:& };:
```

Without a limit this would clone processes until the **host** ground to a halt.
With `pids.max = 30`, the kernel refuses new `fork()`s once the cap is reached —
the bomb sputters out with `can't fork` errors and your host stays responsive.
Press the host's terminal `Ctrl-C` / kill the container to clean up.

> **Why this is safe:** the limit lives on the *cgroup*, which the kernel enforces
> regardless of what's inside the PID namespace. The container literally cannot
> create the 31st process.

### b) Trigger an OOM kill with `--memory`

Start a shell with a tiny 16 MiB memory ceiling:

```bash
sudo ./bin/minidock run --memory 16m alpine:latest /bin/sh
```

Inside, try to allocate far more than 16 MiB. A quick way using Alpine's
busybox-friendly tools:

```sh
# fill a file in tmpfs/RAM, or just spin up a memory hog:
cat /dev/zero | head -c 100m | tail
```

As the process crosses `memory.max`, the kernel's **OOM killer** terminates it.
You'll see the command die (often `Killed`) instead of the host swapping itself
into oblivion.

### c) Watch live usage with `memory.current`

While a container is running, peek at the read-only **`memory.current`** file from
the host to see exactly how many bytes that cgroup is using *right now*:

```bash
# find the container id from:
sudo ./bin/minidock ps
# then, from the host:
cat /sys/fs/cgroup/minidock/<container-id>/memory.current
```

`memory.current` is the kernel's running tally for the cgroup. Compare it to the
value in `memory.max` to see how close the container is to its ceiling.

---

## 9. Exercises

These build directly on the code you just read. Each one is a self-contained
extension.

1. **Add a `stats` command.** Wire a new `stats <container>` subcommand into
   [`internal/cli/commands.go`](../internal/cli/commands.go) that reads
   `memory.current`, `memory.max`, `pids.current`, and `pids.max` from the
   container's cgroup directory and prints them. (Look up the container's id via
   the [state store](../internal/state/state.go).)

2. **Add a `cpu.weight` knob.** `cpu.max` is a hard cap; **`cpu.weight`** is a
   *relative share* (default 100, range 1–10000) used when CPUs are contended. Add
   a `--cpu-weight` flag, thread it through `spec.Resources`, and have
   `cgroups_linux.go` write it to `cpu.weight`. Run two containers with different
   weights and a busy loop in each, then watch how the CPU splits.

3. **Add I/O limits.** The `io` controller throttles block-device bandwidth via
   **`io.max`** (e.g. `8:0 rbps=1048576` = 1 MiB/s reads on device major:minor
   `8:0`). Delegate `+io` in `cgroup.subtree_control`, add an `--io-max` flag, and
   write `io.max`. Verify with `dd` reading a large file inside the container.

---

## Further reading

- `man 7 cgroups` — overview of cgroups v1 and v2 and all the controllers.
- The Linux kernel **cgroup-v2 admin guide**:
  <https://www.kernel.org/doc/html/latest/admin-guide/cgroup-v2.html> — the
  authoritative reference for `cgroup.subtree_control`, `cpu.max`, `memory.max`,
  `pids.max`, the no-internal-process rule, and delegation.
- Next door: [namespaces](01-namespaces.md) (what you SEE) and
  [the re-exec trick](04-the-reexec-trick.md) (how the sync pipe and
  `/proc/self/exe` child actually work).
