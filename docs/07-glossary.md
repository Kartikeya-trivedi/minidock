# Glossary

A plain-language dictionary of every term you meet while reading or extending
**minidock**. Each entry is one to three sentences. Where it helps, an
"*in minidock*" note tells you exactly where the idea shows up in the code, and a
link points to the doc that explains it in depth.

New to a word? Look it up here first, then follow the link. Terms are
alphabetical. See also the [README](../README.md), the [architecture
overview](../ARCHITECTURE.md), and the [TODO](../TODO.md) list of things left for
you to build.

---

### Capability
A fine-grained slice of root's power. Instead of the all-or-nothing root/non-root
split, Linux breaks "superuser" into ~40 *capabilities* (e.g. `CAP_NET_ADMIN` to
configure networking, `CAP_SYS_ADMIN` for mounts). Real container runtimes drop
most capabilities so a "root" process inside the container can't harm the host.

*In minidock:* not done. The container's PID 1 keeps all capabilities it inherited
(you run with `sudo`). Dropping capabilities is a hardening TODO — see the
[TODO](../TODO.md) (hardening phase).

### cgroup (control group)
A kernel feature that **limits and accounts for** a group of processes' resource
use: memory, CPU, process count, and more. Namespaces decide what a process can
*see*; cgroups decide how much it can *use*. There are two versions: cgroups **v1**
(many separate per-controller hierarchies under `/sys/fs/cgroup/<controller>/`) and
cgroups **v2** (one unified hierarchy at `/sys/fs/cgroup`, controllers enabled per
directory). minidock uses v2.

*In minidock:* `internal/cgroups/cgroups_linux.go`. `New(id, Resources)` makes a
directory `minidock/<id>`, enables controllers, and writes `memory.max`,
`pids.max`, `cpu.max`. See [cgroups](02-cgroups.md).

### chroot
The old (1979-era) way to change a process's apparent root directory with the
`chroot()` syscall. It's weak: a privileged process can escape it. Containers use
the stronger `pivot_root` instead.

*In minidock:* not used — minidock uses `pivot_root` for a proper root swap. See
[filesystem & pivot_root](03-filesystem-and-images.md).

### clone
The Linux syscall that creates a new process, with **flags** that say which kernel
structures the child gets fresh copies of. The `CLONE_NEW*` flags each create a new
namespace. In Go you don't call `clone` directly; you set
`SysProcAttr.Cloneflags` and the runtime does it for you.

*In minidock:* `run_linux.go` sets
`Cloneflags = CLONE_NEWUTS | CLONE_NEWPID | CLONE_NEWNS | CLONE_NEWIPC | CLONE_NEWNET`
so the child starts in fresh namespaces. See [namespaces](01-namespaces.md).

### Container
A process (and its children) running with its own isolated view of the system —
its own hostname, process tree, mounts, network, and resource limits — while
sharing the host's kernel. A container is **not** a virtual machine; there's no
guest OS, just isolation features around a normal process.

*In minidock:* the thing `minidock run` creates. Built from namespaces +
cgroups + an OverlayFS rootfs. See [README](../README.md) and
[the engine](04-the-reexec-trick.md).

### Copy-on-write (CoW)
A sharing trick: many readers share one copy of data; the first *writer* gets its
own private copy made on the spot. This lets dozens of containers share read-only
image layers cheaply, only diverging when they change a file.

*In minidock:* OverlayFS gives you CoW. Image layers are read-only (lower); a
container's writes land in its own upper directory. See
[filesystem](03-filesystem-and-images.md).

### Digest / content-addressing
Identifying a blob of data by the hash of its contents (e.g. a SHA-256 *digest*)
instead of by a name. Same bytes always produce the same id, so storage is
automatically de-duplicated and tamper-evident.

*In minidock:* `internal/image/store.go` is content-addressed — a layer's id is the
first 32 hex characters of `sha256(tarball)`. See [images & layers](03-filesystem-and-images.md).

### Image
A read-only, packaged filesystem (plus default command and environment) that you
start a container *from*. An image is built out of one or more stacked layers.

*In minidock:* `internal/image/image.go` —
`Image{ID, Repo, Tag, Layers[], Cmd[], Env[], CreatedAt}`, with `Ref()`
returning `"repo:tag"`. Catalogued in `images/index.json`. See
[images & layers](03-filesystem-and-images.md).

### Layer
One slice of an image's filesystem. Images are built by **stacking** layers; a
union filesystem merges them into a single view. Layers are shareable between
images and cached.

*In minidock:* stored already-extracted as plain directories under
`layers/<id>/`. A `build` adds one new top layer (FROM base + COPY/ENV/CMD). See
[images & layers](03-filesystem-and-images.md).

### Manifest
The metadata document that lists which layers (by digest) and config make up an
image — essentially the image's "table of contents." In the OCI world it's a JSON
file a registry serves.

*In minidock:* the closest thing is `images/index.json` plus each `Image` record's
`Layers[]` field. A full OCI manifest only matters once you implement `pull`. See
[images & layers](03-filesystem-and-images.md).

### Mount namespace
The namespace (`CLONE_NEWNS`) that gives a process its own private list of
**mounts** — so mounting or unmounting filesystems inside the container doesn't
affect the host. It's what makes a per-container root filesystem possible.

*In minidock:* set via `Cloneflags` *and* `Unshareflags = CLONE_NEWNS`; inside it
the engine does `pivot_root`, mounts `/proc`, etc. See
[namespaces](01-namespaces.md) and [filesystem](03-filesystem-and-images.md).

### Namespace
The core isolation primitive: a namespace wraps one kind of global system resource
(hostname, PIDs, mounts, network, IPC, users) so processes inside see their own
private instance. A container is mostly "a process in a bundle of fresh
namespaces."

*In minidock:* created by the `CLONE_NEW*` flags in `run_linux.go`. See
[namespaces](01-namespaces.md).

### OCI (Open Container Initiative)
The industry standard that defines image format, runtime behavior, and the
registry/distribution protocol — so images and runtimes from different vendors
interoperate. Docker, Podman, containerd, etc. all speak OCI.

*In minidock:* minidock uses its own simpler formats for teaching, not full OCI.
Speaking the OCI registry protocol is what the `pull` TODO is about. See
[TODO](../TODO.md).

### OOM killer (out-of-memory killer)
The kernel routine that, when memory runs out, picks a process and kills it to
free RAM. With a cgroup memory limit, a container that exceeds `memory.max` gets
OOM-killed instead of taking down the host.

*In minidock:* triggered by the `memory.max` you set with `--memory`. See
[cgroups](02-cgroups.md).

### OverlayFS (lower / upper / work / merged)
A **union filesystem** built into Linux that stacks directories into one view:
- **lowerdir** — read-only base layers (you can list several; topmost wins).
- **upperdir** — the single writable layer where all changes are recorded.
- **workdir** — scratch space OverlayFS needs internally (must be empty, on the
  same filesystem as upper).
- **merged** — the mountpoint that shows the combined result; this becomes the
  container's `/`.

*In minidock:* `internal/storage/rootfs_linux.go`. `PrepareRootfs` reverses the
layer order so the top layer is first in `lowerdir`, points upper/work at
`containers/<id>/rootfs/`, and returns the `merged` path. See [filesystem](03-filesystem-and-images.md).

### PID 1 / init
The first process in a (PID) namespace, numbered 1. It has special duties: it
reaps orphaned child processes and receives default signal handling. In a
container, the program you launch *becomes* PID 1.

*In minidock:* the child `syscall.Exec`s your command so it replaces the helper and
runs as PID 1 inside the new PID namespace. (A real init reaping zombies is a TODO.)
See [the engine](04-the-reexec-trick.md).

### pivot_root
The syscall that swaps the **root filesystem** of the current mount namespace:
the new root becomes `/`, and the old root is moved aside so you can unmount it.
The proper, harder-to-escape replacement for `chroot`.

*In minidock:* `pivotInto(newroot)` in `run_linux.go` — make `/` private,
bind-mount the new root on itself, `PivotRoot(newroot, .oldroot)`, `chdir("/")`,
then detach and remove `/.oldroot`. See [filesystem & pivot_root](03-filesystem-and-images.md).

### Registry
A server that stores and serves images over HTTP using the OCI distribution
protocol — Docker Hub is the famous one. `docker pull` and `docker push` talk to a
registry.

*In minidock:* there is no registry client yet; `import <tar> <repo:tag>` is the
stand-in for `pull`. A real registry client is the `pull` TODO. See
[images & layers](03-filesystem-and-images.md) and [TODO](../TODO.md).

### rootfs (root filesystem)
The directory tree that a container sees as `/` — its complete userland (e.g. all
of Alpine's `/bin`, `/etc`, `/lib`). minidock assembles a rootfs by overlaying
image layers.

*In minidock:* the `merged` OverlayFS directory produced by `PrepareRootfs`, later
made `/` by `pivot_root`. The `Spec.RootfsPath` field carries it. See
[filesystem](03-filesystem-and-images.md).

### Rootless
Running containers as an ordinary (non-root) user, using **user namespaces** so the
container's "root" maps to your unprivileged host user. Safer, but trickier to set
up.

*In minidock:* not supported — you need `sudo`. User namespaces / rootless mode are
a TODO. See the [TODO](../TODO.md).

### seccomp (secure computing)
A kernel feature that filters which **syscalls** a process may make, shrinking the
attack surface. Docker ships a default seccomp profile blocking dangerous syscalls.

*In minidock:* not applied — the container can make any syscall. Adding a seccomp
filter is a hardening TODO. See the [TODO](../TODO.md) (hardening phase).

### setns
The syscall that lets an existing process **join** an already-existing namespace
(by opening that namespace's file and calling `setns`). This is how you "enter" a
running container.

*In minidock:* needed to implement `exec` (run a command inside a live container);
currently `exec` is a TODO. See [TODO](../TODO.md).

### subtree_control
The cgroups-v2 control file (`cgroup.subtree_control`) that says which controllers
are **enabled for child cgroups**. You must write e.g. `+cpu +memory +pids` to a
cgroup before its children can use `memory.max`, `cpu.max`, etc.

*In minidock:* `cgroups_linux.go` writes `"+cpu +memory +pids"` to
`cgroup.subtree_control` before creating `minidock/<id>`. See [cgroups](02-cgroups.md).

### Sync pipe / file descriptor
A **file descriptor (fd)** is a small integer the kernel hands you to refer to an
open file, socket, or pipe. A **pipe** is a one-way in-memory channel between
processes. A *sync pipe* is a pipe used purely for timing: one side blocks reading
until the other closes its end, turning "the pipe got EOF" into a "go!" signal.

*In minidock:* `run_linux.go` makes `os.Pipe()`, passes the read end to the child as
**fd 3** via `cmd.ExtraFiles`; the child blocks reading fd 3 until the parent has
saved state and added the pid to the cgroup, then closes the write end to release
it. See [the engine](04-the-reexec-trick.md).

### tar
A classic archive format ("tape archive") that bundles a directory tree into one
file, preserving names, permissions, and types. Image layers ship as tarballs.

*In minidock:* `import` takes a `.tar.gz` rootfs; `store.go`'s `extractTar` unpacks
it, handling directories, regular files, and symlinks while guarding against
**path traversal** ("tar slip"). It currently *skips* hardlinks, device nodes, and
OverlayFS whiteouts (all TODOs). See [images & layers](03-filesystem-and-images.md).

### Union filesystem
A filesystem that **merges** several directories into a single logical tree, so
files from different layers appear together. OverlayFS is Linux's built-in union
filesystem.

*In minidock:* OverlayFS is the union filesystem; see the **OverlayFS** entry and
[filesystem](03-filesystem-and-images.md).

### unshare
The syscall (and command-line tool) that moves the **calling** process into new
namespaces, without spawning a child — the counterpart to creating them at clone
time.

*In minidock:* `run_linux.go` sets `Unshareflags = CLONE_NEWNS` so the mount
namespace is unshared cleanly. See [namespaces](01-namespaces.md).

### UTS namespace
The namespace (`CLONE_NEWUTS`) that isolates the **hostname** and NIS domain name,
so a container can set its own hostname without changing the host's. (UTS = "Unix
Time-sharing System," a historical name.)

*In minidock:* enabled by `CLONE_NEWUTS`; the child calls `Sethostname` from the
`--hostname` flag. See [namespaces](01-namespaces.md).

### veth / bridge / NAT
The building blocks of container networking:
- **veth** — a *virtual ethernet* pair, like a pipe with a plug at each end; one
  end sits in the container, the other on the host.
- **bridge** — a virtual switch on the host that veths plug into so containers can
  talk to each other.
- **NAT** (network address translation) — rewrites packet addresses so containers
  can reach the internet through the host's IP.

*In minidock:* not implemented — only `SetupLoopback()` brings `lo` up.
Bridge/veth/NAT is a big TODO in `internal/network/network_linux.go`. See
[networking](05-networking.md) and [TODO](../TODO.md).

### Whiteout
The marker OverlayFS uses in an upper layer to record that a file **was deleted**
in a lower (read-only) layer. In a tar layer it appears as a special `.wh.<name>`
entry.

*In minidock:* `extractTar` currently **skips** `.wh.` entries — so deletions
encoded in a layer aren't honored yet. Handling whiteouts is a TODO. See
[images & layers](03-filesystem-and-images.md).

---

## Try it yourself

1. Pick three terms above you didn't know an hour ago, then `grep` for them in the
   code to see them in action. For example, on Windows in the repo root:

   ```sh
   grep -rn "Cloneflags" internal/
   grep -rn "subtree_control" internal/
   grep -rn "PivotRoot" internal/
   ```

2. For each match, open the file and re-read the surrounding comment. Does the code
   match the definition here? If you spot a mismatch, that's a great first issue.

3. Find one term whose *in minidock* note says "TODO" (e.g. **seccomp**, **veth**,
   **whiteout**) and read its TODO in [TODO](../TODO.md). That's a candidate for
   your first extension.

## Further reading

- `namespaces(7)`, `pid_namespaces(7)`, `user_namespaces(7)` — the namespace family.
- `cgroups(7)` — control groups, including the v1 vs v2 distinction.
- `clone(2)`, `unshare(2)`, `setns(2)` — the namespace syscalls.
- `pivot_root(2)`, `mount(2)`, `chroot(2)` — changing the root filesystem.
- `capabilities(7)`, `seccomp(2)` — privilege and syscall restriction.
- Kernel docs: `Documentation/filesystems/overlayfs.rst` — OverlayFS lower/upper/work.
- The OCI specs at <https://opencontainers.org> — image, runtime, and distribution.
