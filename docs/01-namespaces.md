# Namespaces: how a container gets its own little world

This is the deep dive on **Linux namespaces** — the single most important kernel
feature that makes a container feel like a separate machine. If you read only one
doc to understand minidock, make it this one.

> **Where this runs:** Namespaces are a Linux kernel feature. The minidock CLI
> *builds* and *explores* on Windows, but actually *running* a container needs
> Linux. On Windows 11, use **WSL2** (Windows Subsystem for Linux 2), which is a
> real Linux kernel. Commands that create containers need **root**, so prefix them
> with `sudo`. See [README](../README.md) for the full setup, or run
> `scripts/setup-wsl.sh`.

---

## What problem are we solving?

When you start a normal program, it shares everything with the rest of the
machine: the same hostname, the same list of processes, the same filesystem tree,
the same network interfaces. That is the opposite of a container.

A **namespace** is a kernel trick that gives a process its *own private copy* of
one global resource. Other processes outside the namespace can't see into it. The
process inside genuinely believes its private copy is the only one that exists.

There are several kinds of namespace, one per resource. minidock creates **five**
of them at once when it launches a container, and leaves a sixth (the user
namespace) as a deliberate learning TODO. Here is the map:

```
   resource the namespace isolates        the container therefore gets...
   ----------------------------------      --------------------------------------
   UTS   hostname & domain name        ->  its own hostname (e.g. "demo")
   PID   process ID numbering          ->  its own PID 1; can't see host PIDs
   MNT   the mount table (filesystems) ->  its own "/" via OverlayFS + pivot_root
   IPC   System V IPC / POSIX queues   ->  its own shared-memory / semaphores
   NET   network interfaces, routes... ->  its own empty network stack (just "lo")
   USER  uid/gid mappings  (NOT YET)   ->  would let us drop sudo (rootless). TODO.
```

(UTS stands for "UNIX Time-sharing System" — a historical name; today it just means
the hostname/domainname namespace.)

---

## The actual code

All five namespaces are requested in a single block in
`internal/container/run_linux.go`. This is the heart of the engine. The parent
process builds a command that re-executes minidock itself (`/proc/self/exe`) with a
secret first argument `__child`, then asks the kernel to put that child into fresh
namespaces:

```go
cmd := exec.Command("/proc/self/exe", "__child")
// ... pass the Spec as JSON in the MINIDOCK_SPEC env var ...

cmd.SysProcAttr = &syscall.SysProcAttr{
    Cloneflags: syscall.CLONE_NEWUTS | // new hostname namespace
        syscall.CLONE_NEWPID | // new PID namespace
        syscall.CLONE_NEWNS | // new mount namespace
        syscall.CLONE_NEWIPC | // new IPC namespace
        syscall.CLONE_NEWNET, // new network namespace
    Unshareflags: syscall.CLONE_NEWNS, // see "unshare vs clone" below
}
```

When Go runs `cmd.Start()`, it calls the kernel's **`clone(2)`** system call under
the hood. `clone` is like `fork` (it makes a child process), but it takes extra
flags. Each `CLONE_NEW*` flag tells the kernel: *"don't share this resource with the
parent — give the child a brand-new one."* Five flags, five new namespaces, all
created atomically as the child is born.

The `__child` argument is how the new process knows it is the inside-the-container
half. In `cmd/minidockd/main.go` (the **daemon** binary — the client
`cmd/minidock/main.go` has no `__child` hook):

```go
if os.Args[1] == "__child" {
    container.Child() // we are now running INSIDE the new namespaces
}
```

So minidock runs **twice**: once as the parent (sets up cgroups, calls `clone`)
and once as the child (already inside the namespaces, finishes the setup, then
becomes your program). This re-exec trick is standard for container runtimes,
because you must already be inside the new namespaces to do the rest of the work
(set the hostname, pivot the root, mount `/proc`).

---

## Namespace by namespace

### UTS — your own hostname

Cheapest and easiest to understand. With `CLONE_NEWUTS`, the child gets a private
hostname. The child then calls `syscall.Sethostname(...)` (using the `Hostname`
field from the `Spec`, set by the `--hostname` flag). Changing it inside the
container does **not** change your WSL2 machine's hostname, and vice versa.

### PID — your workload becomes PID 1

This is the namespace that feels most magical. `CLONE_NEWPID` gives the child its
own **process ID numbering** that starts fresh at 1.

The very first process created inside a new PID namespace becomes **PID 1** — the
same number the `init` process has on a real boot. In minidock, after all the setup,
the child calls `syscall.Exec(...)` to replace itself with *your* command (say
`/bin/sh`). Because `Exec` replaces the process in place (keeping the same PID), your
shell *is* PID 1 inside the container.

Two consequences worth understanding:

- Processes inside cannot see or signal processes on the host — they simply don't
  exist in this numbering. Isolation, for free.
- PID 1 has special duties on real systems (reaping orphaned "zombie" processes,
  receiving default signals differently). minidock keeps things simple and doesn't
  ship a real init; for a teaching shell that's fine, but it's why "proper signal
  handling / a tiny init" shows up in [TODO](../TODO.md).

### MNT — your own mount table

`CLONE_NEWNS` gives the child a private **mount namespace**: its own list of which
filesystems are mounted where. (The flag is named `NEWNS` rather than `NEWMNT` for
historical reasons — it was the *first* namespace Linux ever shipped, so it just got
called "new namespace".)

A private mount table is what lets the container have a completely different `/`
without disturbing the host. minidock fills it in two steps, both inside `Child()`:

1. **Build the root filesystem.** `internal/storage/rootfs_linux.go`'s
   `PrepareRootfs` stacks the image's layers with **OverlayFS** and produces a
   single `merged/` directory that the container will see as `/`. (Details live in
   [overlayfs / layered filesystems](03-filesystem-and-images.md).)
2. **Switch into it.** `pivotInto(newroot)` makes that merged directory the new
   root via `pivot_root(2)`, then unmounts the old root so the container can't reach
   back out to the host filesystem.

Without a private mount namespace, those mounts would leak onto your WSL2 system.
With it, they're invisible outside and disappear when the container exits.

### IPC — your own inter-process communication

`CLONE_NEWIPC` isolates **System V IPC** objects (shared memory segments,
semaphores, message queues) and POSIX message queues. Two containers can't
accidentally see or clobber each other's shared-memory segments. It's a smaller
deal for a shell demo, but it's part of being a "real" container, so minidock
includes it.

### NET — your own (empty) network stack

`CLONE_NEWNET` gives the child a completely separate **network namespace**: its own
interfaces, routing table, firewall rules, and ports. A fresh network namespace
starts almost empty — it has only a **loopback** interface (`lo`), and even that
starts *down*.

minidock's `internal/network/network_linux.go` does just one thing:
`SetupLoopback()` brings `lo` up (best-effort, via the `ip` tool) so that
`127.0.0.1` works inside the container. That's it — there is **no** connection to
the outside network yet. The container can talk to itself over loopback but cannot
reach the internet.

Real networking (a bridge on the host, a `veth` pair linking host and container,
and NAT so the container can reach the internet) is a big, well-documented TODO in
that file and in [networking](05-networking.md). It's one of the most rewarding
features to add yourself.

### USER — the rootless future (why you still need `sudo`)

Notice `CLONE_NEWUSER` is **not** in the flags list. A **user namespace** lets a
process have its own uid/gid mapping — so a user who is *unprivileged* on the host
can be *root inside the container* without actually being root on the host.

Because minidock doesn't create one, the parent must already be real root to call
`clone` with the other flags and to do privileged operations like mounting and
`pivot_root`. **That is exactly why every `minidock run` / `import` command needs
`sudo`.** Adding `CLONE_NEWUSER` plus uid/gid maps would make minidock *rootless* —
one of the headline TODOs. There's an exercise for it below.

---

## unshare vs clone vs setns

Three system calls all deal with namespaces. Knowing which does what removes a lot
of confusion:

| call          | meaning                                                        | minidock uses it for |
| ------------- | -------------------------------------------------------------- | -------------------- |
| `clone(2)`    | create a **new** process *and* put it in new namespaces        | starting a container (the `Cloneflags`) |
| `unshare(2)`  | move the **current** process into new namespaces (no new proc) | the `Unshareflags` tweak, below |
| `setns(2)`    | move an **existing** process into an **already-existing** ns   | the future `exec` command |

**Why both `Cloneflags` *and* `Unshareflags: CLONE_NEWNS`?** Go's runtime is
multi-threaded, and there are subtle ordering rules about mount-namespace
propagation. Setting `Unshareflags: CLONE_NEWNS` tells Go to make sure the child
ends up with a properly *un-shared* (private) mount namespace so the mounts done in
`Child()` (the overlay, the `/proc` mount, the pivot) stay contained and don't
propagate back to the host. Think of it as a belt-and-suspenders guarantee for the
mount namespace specifically.

**`setns` and the future `exec`.** Today minidock has no way to "step into" a
*running* container. The planned `exec` command (currently a TODO — see
[TODO](../TODO.md) Phase 5) will use `setns(2)`: given a running container's PID,
open the files under `/proc/<pid>/ns/`, and `setns` into each of that container's
existing namespaces, then run a new command there. That's how `docker exec` works.
Forward link: this is Phase 5 in the roadmap.

---

## Why `/proc` must be remounted after entering the PID namespace

This trips up everyone the first time, so let's be explicit.

`/proc` is a **virtual filesystem**: the kernel generates its contents on the fly.
Each numbered directory `/proc/<pid>/` describes one process. Crucially, *what you
see in `/proc` depends on which PID namespace the mount was created in.*

Our container is now in a fresh PID namespace, but the `/proc` it inherited (or the
one on the host) still reflects the **host's** view — it would show all the host's
processes with their host PID numbers. That breaks the illusion and breaks tools
like `ps`.

So inside `Child()`, *after* pivoting into the new root, minidock mounts a brand-new
proc filesystem:

```go
// (inside Child, after pivotInto)
syscall.Mount("proc", "/proc", "proc", 0, "")
```

Because this mount happens from *inside* the new PID namespace, the kernel populates
it with **only this namespace's** processes, numbered from 1. Now `ps -ef` and
`ls /proc` show just the container's world. This is also why the order matters:
PID namespace first (via `clone`), pivot into the new root, *then* mount `/proc`.

---

## Demonstrations: see the isolation for yourself

Run a container (in WSL2, as root). This assumes you've already imported an Alpine
image — see [README](../README.md) or the [images & layers](03-filesystem-and-images.md) doc.

```bash
sudo ./bin/minidock run --hostname demo --memory 64m --pids 50 alpine:latest /bin/sh
```

Now, **inside** the container shell, try each of these:

```sh
# UTS namespace: our private hostname, set by --hostname
hostname
# -> demo

# PID namespace: the shell is PID 1
echo $$
# -> 1

# PID namespace: ps sees ONLY container processes, numbered from 1
ps -ef
# -> PID 1 is /bin/sh; a tiny handful of processes, none from the host

# MNT namespace + fresh /proc: only our processes appear here too
ls /proc
# -> 1, plus the usual virtual files (cpuinfo, meminfo, mounts, ...)

# MNT namespace: this is the OverlayFS root, NOT your WSL2 filesystem
cat /etc/os-release
# -> "Alpine Linux ..." even though your host is Ubuntu/WSL2
```

Compare with your **host** WSL2 shell (a separate terminal):

```bash
hostname        # your real WSL2 hostname, unchanged by the container
ps -ef | wc -l  # hundreds of processes — the whole machine
```

Same kernel, two completely different views. That's namespaces.

---

## Try it yourself / Exercises

1. **Watch the namespaces from the host.** While a container is running, find its
   PID on the host (`ps -ef | grep minidock`, look for the `__child`) and inspect:

   ```bash
   sudo ls -l /proc/<pid>/ns/
   ```

   Each entry (`uts`, `pid`, `mnt`, `ipc`, `net`, ...) is a magic symlink whose
   target looks like `pid:[4026532...]` — that number is the namespace's identity.
   Compare with your own shell's `/proc/self/ns/`: the numbers differ for exactly
   the five namespaces minidock created, and match for the ones it didn't (like
   `user`). This is the single best way to *prove* the isolation is real.

2. **Add a user namespace (rootless, the big one).** In
   `internal/container/run_linux.go`, add `syscall.CLONE_NEWUSER` to `Cloneflags`
   and fill in `SysProcAttr.UidMappings` / `GidMappings` (map container uid 0 to
   your host uid). If you get it working, `minidock run` no longer needs `sudo`.
   Expect to fight with what mounts are permitted inside a user namespace — that
   friction is the whole lesson. Read `user_namespaces(7)` first.

3. **Prove IPC isolation.** Inside one container, create a System V shared-memory
   segment (e.g. with `ipcmk -M 1024` if available, or a tiny C program), then run
   a *second* container and confirm `ipcs -m` doesn't list it.

4. **Break it on purpose.** Temporarily remove `CLONE_NEWPID` from the flags,
   rebuild, and run again. Now `echo $$` inside is a big host PID and `ps -ef` (if
   you also skip the fresh `/proc` mount) leaks host processes. Put it back and
   watch isolation return. Understanding a feature by removing it is underrated.

---

## Further reading

Man pages (read with `man 7 namespaces` etc. inside WSL2, or online):
`namespaces(7)`, `clone(2)`, `unshare(2)`, `setns(2)`, `pid_namespaces(7)`,
`user_namespaces(7)`.

Sibling docs: [cgroups (resource limits)](02-cgroups.md) ·
[images & layers](03-filesystem-and-images.md) · [overlayfs](03-filesystem-and-images.md) ·
[networking](05-networking.md). See also the
[architecture overview](../ARCHITECTURE.md) and the [TODO roadmap](../TODO.md).
