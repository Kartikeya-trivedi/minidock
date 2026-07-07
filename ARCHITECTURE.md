# minidock Architecture

This is the system-design doc for **minidock**, a tiny teaching container runtime
written in Go. minidock is now a small **engine**: a CLI client (`minidock`) talks
to a long-running daemon (`minidockd`) over an HTTP API, and the daemon supervises
detached containers. Read this once before diving into the code: it explains the
client/daemon split, how the daemon turns itself into a container, how the packages
fit together, and where each idea is explained in depth.

If you just want to run something, jump to the [README](README.md). If you want to
extend the code, read the relevant deep-dive under [docs/](docs/) (linked at the
bottom of each section).

> **Platform note.** The client and daemon build and run on Windows, macOS, and
> Linux, so you can explore `images`, `build`, and `ps` anywhere (the API even works
> over TCP). But actually *creating* a container (`minidock run`) needs Linux kernel
> features (namespaces, cgroups, OverlayFS, `pivot_root`). On Windows 11, do that
> inside **WSL2**, and use `sudo` because the daemon needs root to make containers.

---

## 0. The engine: client, daemon, and supervisor

minidock is split into two programs that build from this one repo:

- **`minidock`** — the CLI *client*. It does almost nothing itself: it turns your
  command into an HTTP request and prints the reply.
- **`minidockd`** — the *daemon* (engine). It owns images and containers and serves
  the API. It is the equivalent of `dockerd` + `containerd` + `runc` folded together.

They talk over the API in `internal/api`: a unix domain socket on Linux
(`~/.minidock/minidock.sock`, like dockerd's `docker.sock`), or a local TCP port on
other platforms.

```
$ minidock run -d alpine /bin/sh        the CLI client
        │  POST /containers/create
        │  POST /containers/{id}/start
        ▼
┌───────────────────────── minidockd ──────────────────────────┐
│  router (net/http ServeMux, "METHOD /path/{id}" patterns)     │
│     │                                                         │
│     ▼                                                         │
│  startContainer():                                            │
│     PrepareRootfs (OverlayFS)  ──▶  container.Spawn ──┐       │
│     record state = running, pid                       │       │
│     go { code := proc.Wait(); state = stopped }  ◀────┘       │
│              (supervises the container in a goroutine)        │
└───────────────────────────────────────────────────────────────┘
        │ /proc/self/exe __child   (launched into new namespaces)
        ▼
   the container: PID 1 running your command
```

**Supervision model.** Each running container is an entry in the daemon's `running`
map holding its `*container.Process`. A goroutine calls `Wait()` and, on exit, flips
the on-disk state to `stopped` and records the exit code. `stop` signals PID 1
(SIGTERM then SIGKILL); `logs` tails the captured log file; `exec` enters the
namespaces with `nsenter`.

**Honest limitation.** Because supervision is *in-process*, containers die if the
daemon dies, and on restart the daemon marks previously-"running" containers as
stopped (`reconcile`). Real Docker decouples them with a per-container **shim**
(`containerd-shim`); doing that here is a TODO (Engine roadmap E5).

Deep dives: [the daemon & API](docs/08-daemon-and-api.md) and
[supervision & lifecycle](docs/09-supervision-and-lifecycle.md).

---

## 1. High level: the daemon re-execs into a container

A container is not a special kind of process. It is just a normal Linux process
that the kernel has put inside its own set of **namespaces** (isolated views of
the hostname, process tree, mounts, network, etc.) and **cgroups** (limits on
memory, CPU, and process count). minidock's whole job is to set those up and then
hand control to the user's command.

minidock does this with a trick used by real runtimes too: **the program
re-executes itself.** There are two roles played by the *same* binary:

- **Parent** — the `minidock run ...` process you launched. It prepares the
  filesystem, creates a cgroup, and asks the kernel to start a child *in new
  namespaces*.
- **Child** — a fresh copy of the binary, started as `/proc/self/exe __child`.
  Because the kernel created it inside new namespaces, the child is already
  isolated. The child finishes the setup that can only happen *from inside*
  (set hostname, switch root filesystem, mount `/proc`) and then replaces itself
  with the user's command (e.g. `/bin/sh`).

The hand-off point is `cmd/minidockd/main.go` (the daemon binary):

```go
// cmd/minidockd/main.go (paraphrased)
func main() {
    if len(os.Args) > 1 && os.Args[1] == "__child" {
        container.Child()      // we ARE the container; finish setup + exec
        return
    }
    daemon.New().Serve()       // normal daemon: owns images/containers, serves the API
}
```

(`cmd/minidock/main.go`, the CLI client, is just `cli.Main(...)` and has no
`__child` hook.) So `__child` is not a command a human types. It is the secret first argument the
parent passes when it re-execs itself. The engine that orchestrates both roles is
`internal/container/run_linux.go`.

Deep dives: [namespaces](docs/01-namespaces.md), [the re-exec trick](docs/04-the-reexec-trick.md).

---

## 2. Sequence diagram: `minidock run alpine /bin/sh`

This is the most important picture in the project. Follow the numbers; the
left column is the **parent** process, the right column is the **child** the
kernel clones into new namespaces.

```
  PARENT process (minidock run)                      CHILD process (/proc/self/exe __child)
  ============================                       =====================================

  cli.Main -> commands.go: parse flags
    --name --hostname --memory --cpus --pids
        |
        v
  image.Store.Get("alpine:latest")
    resolve repo:tag -> ordered layer ids
    LayerDirs() -> [bottom ... top] dirs
        |
        v
  storage.PrepareRootfs(layerDirs, id)
    mount an OverlayFS:
      lowerdir = layers (TOP first, reversed)
      upperdir = containers/<id>/rootfs/upper
      workdir  = containers/<id>/rootfs/work
      merged   = containers/<id>/rootfs/merged   <-- becomes "/"
    returns (mergedPath, cleanup)
        |
        v
  daemon startContainer(): container.Spawn(spec, logfile, logfile)
        |
   (a) cgroups.New(id, Resources)
        write "+cpu +memory +pids" to
        cgroup.subtree_control; mkdir
        minidock/<id>; write memory.max,
        pids.max, cpu.max
        |
   (b) r, w := os.Pipe()    // the SYNC pipe
        child gets read end as fd 3
        |
   (c) cmd = exec.Command("/proc/self/exe","__child")
        env MINIDOCK_SPEC = JSON(spec)
        SysProcAttr.Cloneflags =
          CLONE_NEWUTS|CLONE_NEWPID|CLONE_NEWNS|
          CLONE_NEWIPC|CLONE_NEWNET
        Unshareflags = CLONE_NEWNS
        |
   (d) cmd.Start() ----------------------------->  kernel clones me into NEW namespaces
        |                                             |
        |                                        Child() starts:
        |                                          decode MINIDOCK_SPEC (JSON -> Spec)
        |                                          read(fd 3) ... BLOCKS, waiting for parent
        |                                             |
   (e) daemon records state=running, pid             |  (still blocked)
   (f) cg.AddPid(child.pid)                           |  (still blocked)
        // child is now inside the cgroup            |
        |                                             |
   (g) close(w)  // close write end => fd 3 hits EOF  |
        |  ----- "GO!" signal ---------------------> read(fd 3) returns EOF; unblock
        |                                             |
   (h) cmd.Wait() ... BLOCKS until child exits        Sethostname(spec.Hostname)
        |                                          network.SetupLoopback()  // "lo" up
        |                                          pivotInto(mergedPath):
        |                                            mount("",/,MS_REC|MS_PRIVATE)
        |                                            bind-mount newroot onto itself
        |                                            mkdir newroot/.oldroot
        |                                            PivotRoot(newroot,.oldroot)
        |                                            chdir("/")
        |                                            unmount /.oldroot (MNT_DETACH); rm it
        |                                          mount proc at /proc
        |                                          syscall.Exec("/bin/sh", ...) // becomes PID 1
        |                                             |
        |                                          << user is now at a shell inside the container >>
        |                                             |
        | <----------------------------------------- child exits (user types `exit`)
        v
   (i) proc.Wait() returns exitCode  (in the daemon's supervisor goroutine)
   (j) daemon records state=stopped, exitCode
   (k) cleanup()  // unmount OverlayFS
```

The two things worth memorizing:

1. The kernel does the namespace creation **at `cmd.Start()`**, driven by the
   `Cloneflags` you set. The child is born already isolated.
2. The parent and child rendezvous on the **sync pipe** (fd 3) so the child does
   not start running the user command until the parent has placed it in the
   cgroup. See [section 6](#6-the-sync-pipe-handshake).

Deep dives: [OverlayFS rootfs](docs/03-filesystem-and-images.md),
[pivot_root](docs/03-filesystem-and-images.md), [cgroups](docs/02-cgroups.md).

---

## 3. Data model: the `~/.minidock` directory

All persistent state lives under `~/.minidock` (override with the `MINIDOCK_HOME`
environment variable). `internal/paths/paths.go` computes these paths and
`EnsureAll` creates them. The tree:

```
~/.minidock/
├── images/
│   └── index.json            catalogue: repo:tag -> ordered layer ids,
│                             plus the image's default Cmd[] and Env[]
├── layers/
│   ├── <layer-id>/           one image layer, stored ALREADY-EXTRACTED
│   │   ├── bin/                as a plain directory (not a tarball)
│   │   ├── etc/
│   │   └── ...                layer-id = first 32 hex chars of sha256(tarball)
│   └── <layer-id>/
└── containers/
    └── <container-id>/        one DIRECTORY per container
        ├── state.json        the state record
        │                     {ID,Name,Image,Cmd,Pid,Status,ExitCode,CreatedAt}
        │                     Status = created | running | stopped
        ├── container.log     captured stdout+stderr (what `logs` tails)
        └── rootfs/           per-container OverlayFS working dirs
            ├── upper/        writes the container makes land here
            ├── work/         OverlayFS's internal bookkeeping
            └── merged/       the unified view; the container sees this as "/"
```

Key ideas:

- **Content addressing.** A layer's id is derived from the sha256 of its tarball
  (`internal/image/store.go`), so identical layers dedupe naturally and the id
  doubles as an integrity check.
- **Layers are pre-extracted.** Unlike Docker, minidock extracts each tar into a
  plain directory at import time. That keeps the runtime simple — OverlayFS just
  stacks directories.
- **Images are immutable; containers are not.** The read-only image layers are the
  OverlayFS *lowerdirs*. Everything a running container writes goes into its own
  `containers/<id>/rootfs/upper`, leaving the image untouched.

Deep dives: [images & layers](docs/03-filesystem-and-images.md),
[building images](docs/06-build-and-registry.md).

---

## 4. Package responsibilities

Everything lives under `internal/` except the entry point in `cmd/`. The rule of
thumb: lower rows depend on higher rows, never the other way around.

| Package | File(s) | Responsibility |
|---|---|---|
| `spec` | `internal/spec/spec.go` | The plain data types: `Spec{ID,Name,Image,Cmd,Env,Hostname,RootfsPath,Resources}` and `Resources{MemoryBytes,CPUMax,PidsMax}`. **Leaf package** — depends on nothing else in the project. |
| `paths` | `internal/paths/paths.go` | Resolves `~/.minidock` subdirs (`Base/Images/Layers/Containers/ContainerDir/ContainerLog/Sock`) and `EnsureAll`. |
| `state` | `internal/state/state.go` | `Store` with `Open/Save/Load/Remove/List`; the `Container` record persisted as JSON per container. |
| `image` | `internal/image/{image,store,build}.go` | `Image{ID,Repo,Tag,Layers,Cmd,Env}`, the content-addressed `Store` (`Get/List/Remove/LayerDirs/ImportRootfs`), `extractTar`, and the Minifile `Build`. |
| `cgroups` | `internal/cgroups/cgroups_linux.go` | cgroups v2: `New(id,Resources)` writes the limits, `AddPid` places a process, `Remove` deletes the group. |
| `storage` | `internal/storage/rootfs_linux.go` | `PrepareRootfs` assembles the OverlayFS mount and returns the merged mountpoint plus a cleanup func. |
| `network` | `internal/network/network_linux.go` | `SetupLoopback` brings `lo` up. Bridge/veth/NAT is a documented TODO. |
| `container` | `internal/container/run_linux.go` | **The engine.** `Spawn` (parent orchestration; returns a `*Process` with `Pid/Wait/Signal`) and `Child` (in-namespace setup + exec), including `pivotInto`. |
| `cli` | `internal/cli/{cli,commands}.go` | The HTTP *client*: `cli.go` dispatches commands, `commands.go` parses flags and calls the daemon for `run, ps, images, import, build, rm, rmi, exec, version, help`. |

**Import direction (no cycles):**

```
                 cli
                  |
        +---------+---------+
        v         v         v
    container   image     state
     /  |  \      |          |
    v   v   v     v          v
 cgroups storage network   paths
    \    |    /    |         |
     v   v   v     v         v
   ----------- spec -----------
        (leaf: imported by all, imports none)
```

`spec` sits at the bottom as a leaf so any package can describe a container
without pulling in the engine. `cli` sits at the top and wires everything
together. Nothing imports `cli`, and nothing forms a cycle.

---

## 5. Cross-platform build tags: `_linux.go` vs `_other.go`

minidock leans hard on Linux-only syscalls, yet we want the project to **compile
on Windows and macOS** so a student can explore the code, run `go build ./...`,
and use the non-container commands. The solution is Go **build tags** (also called
build constraints): a comment at the top of a file that tells the compiler "only
include me on these platforms."

Each platform-specific subsystem ships as a **pair** of files:

```
internal/cgroups/cgroups_linux.go     //go:build linux     (the real thing)
internal/cgroups/cgroups_other.go     //go:build !linux    (a stub)

internal/storage/rootfs_linux.go      //go:build linux
internal/storage/rootfs_other.go      //go:build !linux

internal/network/network_linux.go     //go:build linux
internal/network/network_other.go     //go:build !linux

internal/container/run_linux.go       //go:build linux
internal/container/run_other.go       //go:build !linux
```

> Files ending in `_linux.go` get an *implicit* `linux` constraint from their
> name even without the comment; the matching `_other.go` files carry an explicit
> `//go:build !linux` line.

On Linux the compiler picks the real implementation. Everywhere else it picks the
stub, which exposes the **same function signatures** but does nothing useful. For
example `internal/container/run_other.go`'s `Spawn` returns an error telling you to
use WSL2, and its `Child` panics (it should never be reached off Linux).

```
                build for linux                build for windows/macOS
                ===============                =======================
  cgroups.New   -> cgroups_linux.go            -> cgroups_other.go (stub)
  PrepareRootfs -> rootfs_linux.go             -> rootfs_other.go (stub)
  container.Spawn -> run_linux.go (real engine) -> run_other.go ("use WSL2")
```

The payoff:

- `go build ./...` and `go vet`/`go test` pass on Windows.
- `GOOS=linux go build` cross-compiles the real engine from Windows.
- A student gets red squiggles and compile errors *immediately* if they break a
  signature, instead of only finding out inside WSL2.

This build-tag split — `*_linux.go` for the real implementation, `*_other.go` for
the compile-only stub — is exactly what you see in the `cgroups`, `storage`,
`network`, and `container` packages.

---

## 6. The sync-pipe handshake

There is a race hiding in [section 2](#2-sequence-diagram-minidock-run-alpine-binsh).
The parent wants the child to be **inside the cgroup** (so memory/CPU/pid limits
apply) *before* the child runs the user's program. But `cmd.Start()` returns
immediately — the child could otherwise sprint ahead and `exec` `/bin/sh` before
the parent has even written its pid into `cgroup.procs`.

minidock fixes this with a one-way **sync pipe**. A pipe is a kernel buffer with a
read end and a write end; reading from it blocks until data arrives or the write
end is closed. The parent uses *closing the write end* as a "go" signal:

```
  PARENT                                          CHILD
  ======                                          =====
  r, w := os.Pipe()
  child.ExtraFiles = [r]   // r becomes fd 3 in the child
  cmd.Start()  -----------------------------> born in new namespaces
                                               read(fd 3)  --> BLOCKS (pipe still open)
  cg.AddPid(child.pid)                                |
   // limits now apply to the child                   |   (waiting...)
  close(w)  -- write end closed -->  fd 3 reaches EOF; read() returns
                                               proceed: sethostname, pivot_root,
                                               mount proc, exec /bin/sh
```

Why a pipe and not, say, a `sleep`? Because the handshake is **exact**: the child
blocks for precisely as long as it takes the parent to finish cgroup placement —
no longer, no shorter, no guessing. This is the same barrier pattern real runtimes
use to coordinate parent-side setup with the freshly-isolated child.

In the code: the parent's `os.Pipe()` and `cmd.ExtraFiles` wiring live in
`Spawn` (`internal/container/run_linux.go`); the child's blocking `read(fd 3)`
until EOF is the first thing `Child()` does.

Deep dive: [the re-exec & clone trick](docs/04-the-reexec-trick.md).

---

## 7. Where to read next

Each subsystem above has a focused walkthrough under [docs/](docs/):

- [00 — Overview](docs/00-overview.md): the mental model — a container is just a process.
- [01 — Namespaces](docs/01-namespaces.md): what `CLONE_NEWUTS/NEWPID/NEWNS/NEWIPC/NEWNET` each isolate.
- [02 — cgroups](docs/02-cgroups.md): cgroups v2, `subtree_control`, `memory.max`/`cpu.max`/`pids.max`.
- [03 — Filesystem & images](docs/03-filesystem-and-images.md): OverlayFS, `pivot_root`, layers, `extractTar`.
- [04 — The re-exec trick](docs/04-the-reexec-trick.md): `/proc/self/exe __child`, `Cloneflags`, the sync pipe.
- [05 — Networking](docs/05-networking.md): the empty netns today and the bridge/veth/NAT build-out.
- [06 — Build & registry](docs/06-build-and-registry.md): the Minifile subset and the registry protocol.
- [07 — Glossary](docs/07-glossary.md): every term in this project, defined in one place.

And the project-level docs:

- [README](README.md) — quickstart and the golden path.
- [TODO](TODO.md) — the deliberately-unfinished features (`exec`, `pull`, Minifile `RUN`, bridge networking, OverlayFS whiteouts, user namespaces, and more) waiting for you to implement.

---

## Try it yourself

1. **Trace the hand-off.** Open `cmd/minidockd/main.go` and find the `__child`
   check. Then open `internal/container/run_linux.go` and locate (a) where `Spawn`
   sets `Cloneflags`, and (b) the first `read` in `Child`. Match them to steps
   (c), (d), and (g) in the [sequence diagram](#2-sequence-diagram-minidock-run-alpine-binsh).

2. **Prove the build-tag split.** On Windows, run:

   ```sh
   go build ./...                 # builds: stubs are selected
   GOOS=linux go build ./...      # cross-compiles the real engine
   ```

   Then open `internal/container/run_other.go` and read the message `Spawn` returns
   off Linux.

3. **See the data model fill up.** In WSL2:

   ```sh
   sudo ./bin/minidock import alpine-minirootfs-*.tar.gz alpine:latest
   ls -R ~/.minidock/images ~/.minidock/layers
   sudo ./bin/minidock run --hostname demo alpine:latest /bin/sh
   # in another terminal, while it runs:
   ls ~/.minidock/containers/*/ ~/.minidock/containers/*/rootfs/
   ```

   Confirm you can see `rootfs/{upper,work,merged}` and a `state.json` whose `Status`
   flips from `running` to `stopped` after you `exit`.

## Further reading

`namespaces(7)`, `clone(2)`, `cgroups(7)`, `pivot_root(2)`, `mount(2)`,
`pipe(7)`, and the kernel's `Documentation/filesystems/overlayfs.rst`
(`man overlayfs`).
