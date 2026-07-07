# minidock

**A tiny container engine you can read in an afternoon.** minidock is a from-scratch,
heavily-commented re-implementation of the core ideas behind Docker — built to learn,
not to ship. It now has the architecture of a real engine: a **client** (`minidock`)
that talks to a long-running **daemon** (`minidockd`) over an HTTP API, and the daemon
supervises **detached, long-lived containers** using real Linux namespaces, cgroups v2,
and OverlayFS.

```
   minidock (CLI client)                 minidockd (daemon / engine)
   ─────────────────────                 ──────────────────────────────────
   run / ps / logs / exec  ──HTTP/REST──▶  Engine API (unix socket on Linux)
   stop / images / build                  ├─ image store   (import / build)
                                          ├─ supervisor    (detached containers)
                                          │    └─ container.Spawn → namespaces
                                          │        + cgroups + OverlayFS pivot
                                          ├─ logs          (captured to files)
                                          └─ state         (per-container dirs)
```

This is Docker's `docker` ↔ `dockerd` split, with `containerd` + `runc` folded in for clarity.

## What you'll learn

- **Namespaces** — how `CLONE_NEWUTS/NEWPID/NEWNS/NEWIPC/NEWNET` isolate a process
- **cgroups v2** — capping a container's memory, CPU, and process count
- **Union filesystems** — stacking read-only image layers + a writable layer with OverlayFS
- **Images & layers** — content addressing, importing a rootfs, building from a `Minifile`
- **The re-exec trick** — how a Go program becomes a container via `/proc/self/exe`
- **Engine architecture** — a client/daemon split, a REST API, and supervising detached containers

> [!IMPORTANT]
> Container isolation is a **Linux** feature. On Windows you can build and explore the whole
> project, and the client/daemon API works (over TCP), but to actually **run containers** use
> **WSL2** (`wsl --install`) or a Linux VM. The daemon needs **root** and **cgroup v2**.

## Quickstart

### (A) Build & explore on Windows

The whole project compiles natively and the API works; only starting a container needs Linux.

```powershell
# from the repo root: C:\Projects\airflowll\minidock
go build -o bin\minidock.exe  .\cmd\minidock
go build -o bin\minidockd.exe .\cmd\minidockd

.\bin\minidockd.exe              # start the daemon (listens on TCP 127.0.0.1:2475)
# in another terminal:
.\bin\minidock.exe version       # shows client AND daemon versions
.\bin\minidock.exe images
```

`run` will create the container and then fail at the OverlayFS step (Linux-only) — that's expected on Windows.

### (B) Run real containers in WSL2 / Linux

```bash
# build both binaries
make build           # or: go build -o bin/minidock ./cmd/minidock && go build -o bin/minidockd ./cmd/minidockd

# one-shot setup: builds, downloads Alpine, starts the daemon, imports, runs a demo
bash scripts/setup-wsl.sh

# or do it by hand:
sudo ./bin/minidockd &                                   # start the engine
sudo ./bin/minidock import alpine-minirootfs-*.tar.gz alpine:latest
sudo ./bin/minidock run -d --name web --memory 64m --pids 50 \
     alpine:latest /bin/sh -c 'while true; do echo tick; sleep 1; done'
sudo ./bin/minidock ps
sudo ./bin/minidock logs -f web
sudo ./bin/minidock exec web ps -ef     # only the container's processes!
sudo ./bin/minidock stop web
```

## Command reference

| Command | Description |
|---|---|
| `minidock run [-d] [flags] <image> [cmd...]` | Create + start a container (`-d` = detached) |
| `minidock ps` | List containers and their status |
| `minidock start <id>...` | Start a created/stopped container |
| `minidock stop [-t secs] <id>...` | SIGTERM, then SIGKILL after a grace period |
| `minidock kill [-s SIG] <id>...` | Send a signal (KILL/TERM/INT) |
| `minidock logs [-f] <id>` | Show (or follow) captured output |
| `minidock exec <id> <cmd...>` | Run a command inside a running container |
| `minidock inspect <id>` | Full container configuration as JSON |
| `minidock rm <id>...` | Remove stopped containers |
| `minidock images` | List images |
| `minidock import <tar> <repo:tag>` | Import a rootfs tarball (minidock's "pull") |
| `minidock build -t <repo:tag> [ctx]` | Build an image from a `Minifile` |
| `minidock rmi <repo:tag>...` | Remove images |
| `minidock version` | Client + daemon versions |

`run` flags: `--name`, `--hostname`, `--memory` (e.g. `64m`), `--cpus` (e.g. `0.5`), `--pids`, `-d`.

## How it works in 60 seconds

1. `minidock run` sends `POST /containers/create` then `/start` to the daemon over a unix socket.
2. The daemon creates a **cgroup**, stacks the image layers into a writable root with **OverlayFS**,
   and calls `container.Spawn`.
3. `Spawn` launches `/proc/self/exe __child` with `Cloneflags` so the kernel drops it into fresh
   **namespaces**; a sync pipe releases it once it's in the cgroup.
4. The child sets the hostname, **`pivot_root`**s into the image, mounts `/proc`, and `exec`s your
   command — becoming **PID 1** of the container.
5. The daemon keeps the process handle, streams its output to a **log file**, and a goroutine waits
   for exit to update state. `stop` signals PID 1; `logs` tails the file; `exec` uses `nsenter`.

See [ARCHITECTURE.md](ARCHITECTURE.md) for diagrams.

## Project layout

```
cmd/minidock/      CLI client (talks to the daemon)
cmd/minidockd/     daemon entry (+ the __child re-exec hook)
internal/
  api/             wire types + HTTP client (unix socket / TCP)
  daemon/          the engine: HTTP router + container supervisor
  container/       Spawn / Wait / Signal / Exec / Child (namespaces, pivot_root)
  cgroups/         cgroups v2 limits
  storage/         OverlayFS rootfs assembly
  image/           image model, content-addressed store, Minifile build
  network/         loopback today; bridge/veth/NAT is a TODO
  state/           per-container on-disk records
  spec/  paths/  version/   small leaf packages
```

## Suggested learning path

1. [docs/00-overview.md](docs/00-overview.md) — the mental model (a container is just a process)
2. [docs/01-namespaces.md](docs/01-namespaces.md) → [02-cgroups.md](docs/02-cgroups.md) → [03-filesystem-and-images.md](docs/03-filesystem-and-images.md) → [04-the-reexec-trick.md](docs/04-the-reexec-trick.md)
3. [docs/08-daemon-and-api.md](docs/08-daemon-and-api.md) — the client/daemon split and the REST API
4. [docs/09-supervision-and-lifecycle.md](docs/09-supervision-and-lifecycle.md) — detached containers, logs, stop/exec
5. [ARCHITECTURE.md](ARCHITECTURE.md), then start building from [TODO.md](TODO.md)

## Status: real vs TODO

| Works today | Left to build (see [TODO.md](TODO.md)) |
|---|---|
| client/daemon + REST API | image **pull** from an OCI registry |
| detached, supervised containers | **bridge networking** (veth + NAT) |
| namespaces, cgroups v2, OverlayFS | **volumes** / bind mounts |
| logs, stop/kill, exec (`nsenter`) | interactive `-it` (TTY + stdin attach) |
| `import`, `build` (FROM/COPY/ENV/CMD) | Minifile **RUN**, build cache |
| per-container state | shim to **decouple** containers from the daemon, restart policies |

## Requirements

- Go 1.22+
- To run containers: Linux (WSL2 works) with **cgroup v2** and **OverlayFS**, and **root**
- `nsenter` (util-linux) for `exec`

## License

MIT — built for learning. Use it, break it, extend it.
