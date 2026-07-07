# 00 — Overview: The Mental Model

Welcome to **minidock**, a tiny container runtime you can actually read. Docker and
its friends are huge; minidock is deliberately small and over-commented so you can
see the whole machine at once. This page gives you the mental model. The rest of the
docs zoom in on each piece.

The single most important idea:

> **A container is just a process.**

Not a tiny computer. Not a virtual machine. A perfectly ordinary Linux process — the
same kind that runs your shell or your editor — that has simply been *lied to* about
the world around it. The Linux kernel does the lying for us, through a handful of
features. minidock is the program that asks the kernel to tell those lies.

## VM vs container

People often confuse virtual machines and containers because both "isolate" things.
They isolate at completely different layers.

A **virtual machine (VM)** emulates hardware. It boots its *own* operating system
kernel on top of that fake hardware. Two VMs on one host are running two separate
kernels that don't know about each other. That's strong isolation, but it's heavy:
each VM needs its own memory for its own kernel, takes seconds to boot, and ships a
whole OS image.

A **container** has *no* kernel of its own. It shares the **host kernel** with every
other container and with the host itself. The isolation isn't a second kernel — it's
the *one* kernel agreeing to show each process a restricted view of the system. That's
why containers start in milliseconds and weigh almost nothing: there's no second OS to
boot, just a process with blinders on.

```
        VIRTUAL MACHINES                         CONTAINERS
   (each has its own kernel)             (all share ONE host kernel)

  +----------+   +----------+         +----------+   +----------+
  |  app A   |   |  app B   |         |  app A   |   |  app B   |
  | guest OS |   | guest OS |         | (process)|   | (process)|
  | g-kernel |   | g-kernel |         +----------+   +----------+
  +----------+   +----------+              |              |
       |              |                    +------+-------+
   +-----------------------+                      |
   |     hypervisor        |              +-----------------+
   +-----------------------+              |   host kernel   |
   |     host kernel       |              +-----------------+
   +-----------------------+              |    hardware     |
   |      hardware         |              +-----------------+
   +-----------------------+
```

This is also the headline reason minidock's `run` command is **Linux-only**: the
"lies" are Linux kernel features (namespaces, cgroups, `pivot_root`). They don't exist
on the Windows kernel. On Windows you can still *build* minidock and use the catalogue
commands (`images`, `build`, `ps`) — but to actually launch a container you run inside
**WSL2** (Windows Subsystem for Linux 2), which gives you a real Linux kernel. More on
that below.

## The four pillars

If a container is "a process with blinders on," then a runtime's whole job is putting
the blinders on correctly. minidock uses four kernel mechanisms. A useful way to
remember them:

| Pillar | One-line job | The question it answers |
|--------|--------------|-------------------------|
| **Namespaces** | isolate what a process can *see* | "What world is around me?" |
| **Cgroups** | limit what a process can *use* | "How much can I consume?" |
| **Root filesystem swap** | redefine what `/` *is* | "What does my disk look like?" |
| **Image / layer model** | provide that filesystem | "Where did `/` come from?" |

### 1. Namespaces — what you can SEE

A **namespace** is a kernel feature that gives a process its own private copy of some
global resource. Put a process in a new *PID namespace* and it sees its own process
numbering, starting at PID 1 — it literally cannot see processes outside. A new *UTS
namespace* gives it its own hostname. A new *network namespace* gives it its own,
empty network stack. There are namespaces for mounts, IPC, and more.

minidock asks for five of them at once when it launches the child process, using the
`Cloneflags` field in `run_linux.go`:
`CLONE_NEWUTS | CLONE_NEWPID | CLONE_NEWNS | CLONE_NEWIPC | CLONE_NEWNET`.

Namespaces are how a container can run `hostname` and `ps -ef` and see only itself.
Deep dive: [namespaces](01-namespaces.md).

### 2. Cgroups — what you can USE

Namespaces hide things; they don't *limit* things. A process that can only see itself
can still try to eat all the RAM on the host. **Control groups (cgroups)** are the
kernel feature that caps resource *consumption*: memory, CPU time, number of
processes, and more.

minidock uses **cgroups v2** (the modern unified hierarchy at `/sys/fs/cgroup`). When
you pass `--memory 64m`, `--cpus 0.5`, or `--pids 50`, those become files the kernel
enforces (`memory.max`, `cpu.max`, `pids.max`). Deep dive: [cgroups](02-cgroups.md).

### 3. Root filesystem swap — what `/` IS

A process in a fresh mount namespace still sees the *host's* files. To make it feel
like a different machine, the runtime swaps out the root directory: it makes some other
directory become `/`. The classic tool people reach for is `chroot`; minidock uses the
stronger, modern `pivot_root` (in `pivotInto` inside `run_linux.go`), which atomically
swaps the root and then unmounts the old one so the container can't escape back to it.

After the swap, the container mounts a fresh `/proc` so tools like `ps` work, and the
process `exec`s your command — which then becomes **PID 1** inside the container. Deep
dive: [filesystem](03-filesystem-and-images.md) (rootfs swap, OverlayFS, `pivot_root`).

### 4. Image / layer model — where the filesystem comes from

The directory we pivot into has to contain a real, working userland: `/bin/sh`,
`/etc`, libraries, and so on. That comes from an **image**. An image in minidock is an
ordered stack of **layers** (each layer is just an extracted directory of files),
plus a default command and environment.

At run time minidock stacks the layers with **OverlayFS**, a Linux filesystem that
merges several read-only directories under one writable layer, so the container gets a
single unified `/` it can write to without modifying the underlying image. You get
images either by `import`ing a rootfs tarball (minidock's stand-in for `docker pull`)
or by `build`ing one from a tiny Dockerfile-like file. Deep dives:
[images](03-filesystem-and-images.md) and [build](06-build-and-registry.md).

## Putting it together: one `run`, end to end

When you type `minidock run ... alpine:latest /bin/sh`, here's the shape of what
happens (the gory details live in the per-topic docs):

0. `minidock run` is a thin client: it sends an HTTP request to the `minidockd`
   daemon, and the **daemon** is the process that performs the steps below (the cgroup
   setup and the re-exec, via `container.Spawn`).
1. The parent process creates a cgroup and writes your limits into it.
2. It re-executes *itself* (`/proc/self/exe __child`) with the new namespaces
   requested via `Cloneflags`, so the child is born already isolated.
3. A small pipe synchronizes parent and child: the child waits until the parent has
   recorded its PID and added it to the cgroup, then the parent closes the pipe to say
   "go."
4. The child sets its hostname, brings up loopback, **pivots into** the OverlayFS root,
   mounts `/proc`, and finally `exec`s `/bin/sh`, which becomes PID 1.

That re-exec-yourself trick is the heart of the engine. It gets its own walkthrough:
[the engine](04-the-reexec-trick.md).

## Expectations and limits

minidock is a **teaching** runtime, not a production one. Some things are deliberately
left unfinished so *you* can finish them — `exec` into a running container, `pull` from
a real registry, `RUN` in the build file, real bridge/veth networking, OverlayFS
whiteouts, user namespaces for rootless mode, and more. They're called out in
[TODO](../TODO.md), and each concept doc points at the TODO that builds on it.

Also remember the platform rule:

- **Windows:** builds and the catalogue commands work (`go build ./cmd/minidock`,
  then `images` / `build` / `ps`).
- **Linux / WSL2:** required to actually `run` a container. Commands that create
  containers need **root**, so use `sudo`. On Windows, do this inside a WSL2 distro.

A minimal taste (in WSL2, as root):

```bash
# build the binary
go build ./cmd/minidock

# import a base image (minidock's "docker pull")
sudo ./bin/minidock import alpine-minirootfs-*.tar.gz alpine:latest

# launch a container and get a shell inside it
sudo ./bin/minidock run --hostname demo --memory 64m --pids 50 alpine:latest /bin/sh
```

Inside that shell, `hostname`, `ps -ef`, and `cat /etc/os-release` will prove you're in
an isolated world. (`scripts/setup-wsl.sh` automates the download, build, and import.)

## Read next — your map through the docs

Read these roughly in order. Each builds on the last.

1. [01 — Namespaces](01-namespaces.md): what you can SEE. The five namespaces minidock
   uses and the `Cloneflags`.
2. [02 — Cgroups](02-cgroups.md): what you can USE. cgroups v2 and the `--memory` /
   `--cpus` / `--pids` flags.
3. [03 — Filesystem](03-filesystem-and-images.md): what `/` IS. OverlayFS and `pivot_root`.
4. [04 — Images](03-filesystem-and-images.md): where `/` comes from. Layers, the content-addressed
   store, and `import`.
5. [05 — Build](06-build-and-registry.md): building images from a Minifile (`FROM` / `COPY` / `ENV`
   / `CMD`), and why `RUN` is a TODO.
6. [06 — The engine](04-the-reexec-trick.md): the full `Spawn` / `Child` walkthrough, the re-exec
   trick, and the sync pipe.
7. [08 — Daemon and API](08-daemon-and-api.md): the `minidockd` daemon, the HTTP API,
   and how the client talks to it.
8. [09 — Supervision and lifecycle](09-supervision-and-lifecycle.md): how the daemon
   spawns, waits on, and records the state of containers.

Background and project-level docs:
[README](../README.md) · [architecture](../ARCHITECTURE.md) · [TODO](../TODO.md).

## Try it yourself

You don't need to run a container to start building intuition:

1. On Windows, run `go build ./cmd/minidock` and then `bin/minidock help`. Notice which
   commands work without Linux (catalogue) and which will refuse (`run`).
2. Run `bin/minidock run alpine:latest /bin/sh` on plain Windows and read the message it
   prints. Why does it tell you to use WSL2? (Hint: which kernel are you on?)
3. Sketch, from memory, which of the four pillars answers each question: "How much RAM
   can I use?", "What's my hostname?", "What's in my `/bin`?", "Can I see the host's
   processes?"

## Further reading

- `namespaces(7)` — the umbrella man page for Linux namespaces
- `cgroups(7)` — control groups, including the v2 hierarchy
- `pivot_root(2)` — the syscall behind the root filesystem swap
- `overlayfs` — kernel docs for the union filesystem that stacks image layers
