# minidock — Learning Roadmap & TODO

This is a **phased learning roadmap**, not a bug tracker. Each phase builds a real skill on top of
the last. Work top-to-bottom. Inside a phase, do the checkboxes in order.

Every phase has:

- **Goal** — what you'll be able to do at the end.
- **Files to touch** — where the code lives (real paths in this repo).
- **Acceptance criteria** — concrete, observable proof you finished.
- **Hints** — where to look and what to watch out for.
- **Deep-dive doc** — the matching write-up in [`docs/`](docs/) (and the [architecture](ARCHITECTURE.md) overview).

A quick vocabulary note before we start. A **container** is just a normal Linux process that has been
given its own private view of the system (its own hostname, process list, filesystem root, network, and
so on) plus limits on how much CPU/memory/processes it can use. minidock builds that with two Linux
features: **namespaces** (private views) and **cgroups** (limits). We'll meet both below.

> **Platform reality check.** The CLI *builds and runs* on Windows (`go build ./cmd/minidock`), so you can
> explore `images`, `build`, `ps` anywhere. But `minidock run` actually **creates a container**, and that
> needs the Linux kernel. On Windows you run it inside **WSL2** (Windows Subsystem for Linux 2, a real
> Linux kernel that ships with Windows 11). Off Linux, the engine just prints a message telling you to use
> WSL2 — see `internal/container/run_other.go`. Commands that create containers need **root**, so prefix
> them with `sudo`.

See also: [README](README.md) · [ARCHITECTURE](ARCHITECTURE.md) · [docs index](docs/)

---

## Where the engine stands now

minidock is already a client/daemon **engine** (`minidock` ↔ `minidockd`; see
[docs/08-daemon-and-api.md](docs/08-daemon-and-api.md) and
[docs/09-supervision-and-lifecycle.md](docs/09-supervision-and-lifecycle.md)). Working today:
the client/daemon REST API, **detached supervised containers** (`run -d`), `ps`, `logs -f`,
`stop`/`kill`, `exec` (via `nsenter`), `inspect`, `import`, and `build`.

> **Run order now:** start the daemon first (`sudo ./bin/minidockd`), then use `minidock`.
> Where older phases below say `minidock run …` directly, start the daemon first — the client
> no longer runs containers itself, it asks the daemon to.

So parts of the phases below (especially lifecycle and `exec`) are now **partly done in the
daemon** — your job there shifts to *improving* them. The phases still teach the underlying
mechanics, which is the point.

### Engine roadmap (build these next)

- [ ] **E1 — Registry pull.** Implement `minidock pull` against an OCI registry (token auth,
      manifest, blob download, sha256 verify). See [docs/06-build-and-registry.md](docs/06-build-and-registry.md).
- [ ] **E2 — Bridge networking.** Real connectivity (bridge + veth + NAT) and `--publish`.
      See [docs/05-networking.md](docs/05-networking.md).
- [ ] **E3 — Volumes / bind mounts.** Mount host paths into the rootfs before `pivot_root`.
- [ ] **E4 — Interactive `-it`.** TTY allocation + stdin attach (HTTP connection hijack) so
      `minidock run -it alpine /bin/sh` gives a real shell.
- [ ] **E5 — Decouple supervision (shim).** A per-container shim so containers survive a daemon
      restart; the daemon re-attaches on startup instead of marking them stopped.
- [ ] **E6 — Restart policies & healthchecks.** `--restart always/on-failure`, periodic probes.
- [ ] **E7 — `minidock compose`.** Bring up a multi-container app from a small YAML file.

The original Phase 0–8 below still apply for the mechanics underneath each of these.

---

## Phase 0 — Get it running

**Goal:** Stand up the toolchain, build minidock, import a real root filesystem, and launch an
interactive shell inside an isolated container. Prove the isolation with your own eyes.

**Files to touch:** none yet — you're a *user* this phase.

- [ ] **Install Go (1.21+).** On Windows, grab the MSI from the official Go site. Verify:
      ```powershell
      go version
      ```
- [ ] **Enable WSL2** (one-time, from an Administrator PowerShell), then reboot:
      ```powershell
      wsl --install
      ```
      This installs a Linux distro (Ubuntu by default) on the WSL2 kernel. Everything from step "import"
      onward happens **inside** that Linux shell, not in PowerShell.
- [ ] **Build the CLI.** From the repo root, either OS:
      ```bash
      go build ./cmd/minidock     # produces bin/minidock (or bin/minidock.exe on Windows)
      # or, if a Makefile target exists:
      make build
      ```
- [ ] **Sanity-check the CLI builds Linux too** (cross-compile, proves the `//go:build` split is intact):
      ```bash
      GOOS=linux go build ./...
      ```
- [ ] **Get a root filesystem.** In WSL2, download a tiny Alpine Linux rootfs (Alpine is a ~5 MB Linux
      distro, perfect for this):
      download `alpine-minirootfs-*.tar.gz` from
      `dl-cdn.alpinelinux.org/alpine/latest-stable/releases/x86_64/`.
      Shortcut: `scripts/setup-wsl.sh` automates the download, the build, and the import below.
- [ ] **Import it as an image.** `import` is minidock's stand-in for `docker pull` — it unpacks a tarball
      into an extracted layer and records it in the image catalogue:
      ```bash
      sudo ./bin/minidock import alpine-minirootfs-*.tar.gz alpine:latest
      sudo ./bin/minidock images        # alpine:latest should appear
      ```
- [ ] **Run a shell in a container:**
      ```bash
      sudo ./bin/minidock run --hostname demo --memory 64m --pids 50 alpine:latest /bin/sh
      ```
- [ ] **Verify the isolation from inside the shell:**
      ```sh
      hostname              # prints "demo", not your host's name  -> UTS namespace
      ps -ef                # only a couple of processes, your sh is PID 1 -> PID namespace
      cat /etc/os-release   # says Alpine, not Ubuntu/your host    -> mount namespace + new rootfs
      ```
      Type `exit` to leave. Then on the host:
      ```bash
      sudo ./bin/minidock ps    # the container shows as stopped with its exit code
      ```

**Acceptance criteria:** `minidock images` lists `alpine:latest`; a `run` drops you into a shell where
`hostname` is `demo` and `ps -ef` shows your shell as **PID 1**; after exit, `minidock ps` records it as
stopped.

**Deep-dive:** [Getting started](docs/00-overview.md) · [Architecture overview](ARCHITECTURE.md)

---

## Phase 1 — Understand the code

**Goal:** Read the whole engine in a sensible order and be able to explain, out loud, what each package
does and how a single `run` flows from CLI to PID 1.

**Files to touch:** all of them, for reading. Add your own `// NOTE:` comments as you go.

- [ ] **Read the packages in `docs/` order**, leaf-first so nothing references something you haven't met:
      - [ ] [`internal/spec/spec.go`](internal/spec/spec.go) — the `Spec` struct (`ID,Name,Image,Cmd,Env,
            Hostname,RootfsPath,Resources`) and `Resources{MemoryBytes, CPUMax, PidsMax}`. This is the
            "container blueprint" passed everywhere.
      - [ ] [`internal/paths/paths.go`](internal/paths/paths.go) — where everything lives under `~/.minidock`
            (`images/`, `layers/`, `containers/`). `EnsureAll` creates them; each container gets its own
            `containers/<id>/` dir holding `state.json`, `container.log`, and `rootfs/`.
      - [ ] [`internal/state/state.go`](internal/state/state.go) — the `Store` (`Open/Save/Load/Remove/List`)
            and the `Container` record (`Status = created|running|stopped`).
      - [ ] [`internal/image/image.go`](internal/image/image.go) + [`store.go`](internal/image/store.go) —
            content-addressed layers (id = first 32 hex of the tarball's sha256), `extractTar`, `LayerDirs`.
      - [ ] [`internal/image/build.go`](internal/image/build.go) — the Minifile parser (`FROM/COPY/ENV/CMD`).
      - [ ] [`internal/cgroups/cgroups_linux.go`](internal/cgroups/cgroups_linux.go) — the limits.
      - [ ] [`internal/storage/rootfs_linux.go`](internal/storage/rootfs_linux.go) — OverlayFS assembly.
      - [ ] [`internal/network/network_linux.go`](internal/network/network_linux.go) — `SetupLoopback`.
      - [ ] [`internal/container/run_linux.go`](internal/container/run_linux.go) — **the engine**.
      - [ ] [`internal/cli/cli.go`](internal/cli/cli.go) + [`commands.go`](internal/cli/commands.go) — the
            command surface.
- [ ] **Trace one `run` end-to-end on paper.** Follow the re-exec dance: `minidockd/main.go` sees argv[1]==`__child`?
      The daemon's `startContainer` calls `container.Spawn`, which `exec.Command("/proc/self/exe","__child")` to
      re-run *itself* (the daemon binary) as the child; the child detects `__child` and calls `container.Child()`.
      Draw the arrows:
      ```
      daemon startContainer ──► container.Spawn (parent)
                     │  cgroups.New + limits
                     │  os.Pipe()  (child gets READ end as fd 3)
                     │  exec.Command("/proc/self/exe","__child")
                     │     Cloneflags = NEWUTS|NEWPID|NEWNS|NEWIPC|NEWNET
                     │  cmd.Start(); save running; cg.AddPid(pid)
                     │  close write end  ──── "go!" ───►  Child() unblocks (was reading fd 3 to EOF)
                     │  cmd.Wait()                          Sethostname
                     ▼                                      SetupLoopback
                  save stopped + exit code                 pivotInto(rootfs); mount /proc
                                                            syscall.Exec(user cmd)  ── becomes PID 1
      ```
- [ ] **Understand the sync pipe.** Why does the child block reading **fd 3** until EOF before doing
      anything? Because the *parent* must add the child's PID to the cgroup and save state **before** the
      child runs the user command. Closing the write end is the parent's "go" signal.
- [ ] **Run with different flags and watch behavior change:** vary `--hostname`, `--name`, `--memory`,
      `--pids`, `--cpus`, and pass different commands (`/bin/sh`, `hostname`, `cat /etc/os-release`).

**Acceptance criteria:** You can, without looking, name the five namespaces in `Cloneflags`
(UTS, PID, NS=mount, IPC, NET), explain what `pivotInto` does, and explain *why* the fd-3 pipe exists.

**Deep-dive:** [namespaces](docs/01-namespaces.md) · [the re-exec trick](docs/04-the-reexec-trick.md) ·
[pivot_root & mounts](docs/03-filesystem-and-images.md) · [ARCHITECTURE](ARCHITECTURE.md)

---

## Phase 2 — Resource limits (cgroups)

**Goal:** Prove cgroups actually constrain a container, then surface live usage with a new `stats` command.
A **cgroup** ("control group") is a kernel feature that caps a group of processes' CPU, memory, and process
count. minidock uses **cgroups v2**, mounted at `/sys/fs/cgroup`.

**Files to touch:** [`internal/cgroups/cgroups_linux.go`](internal/cgroups/cgroups_linux.go),
[`internal/cli/commands.go`](internal/cli/commands.go).

- [ ] **Prove `--pids` works with a fork bomb.** A fork bomb spawns processes forever; the `pids`
      controller should cap it instead of taking down WSL2. Inside a container started with `--pids 50`:
      ```sh
      :(){ :|:& };:
      ```
      It should hit the limit and stop spawning (you'll see "can't fork"), **not** freeze your machine.
      Exit and confirm the box is still healthy. (Keep the limit small the first time.)
- [ ] **Prove `--memory` works with a memory hog.** Start a container with `--memory 64m`, then allocate
      past it (e.g. a tight script that keeps appending to a string, or `cat /dev/zero` into memory). The
      kernel OOM-killer should kill the process when it crosses `memory.max`, not your host.
- [ ] **Observe CPU throttling.** Recall the `--cpus` mapping: `0.5` means half a core, written to
      `cpu.max` as `"50000 100000"` (50 000 µs of CPU per 100 000 µs period). Run a busy loop with
      `--cpus 0.5` and watch `top`/`htop` on the host show it pinned near 50% of one core.
- [ ] **Find the live cgroup files** for a running container at
      `/sys/fs/cgroup/minidock/<id>/` — note `memory.current`, `memory.max`, `pids.current`, `pids.max`,
      `cpu.stat`, `cpu.max`. `cat` them by hand first so you know what you're reading.
- [ ] **Implement `minidock stats <id>`.** Add a command that reads those files for a container and prints
      a tidy table (memory current/max, pids current/max, CPU usage from `cpu.stat`). Wire it into the
      command dispatch in [`commands.go`](internal/cli/commands.go); the path is
      reading the cgroup dir for the container (the cgroup is `minidock/<id>` under `/sys/fs/cgroup`).
      *Hint:* the cgroup id is the container id — the same one `cgroups.New(id, ...)` used.

**Acceptance criteria:** A fork bomb under `--pids 50` is contained and the host survives; a memory hog
under `--memory 64m` is OOM-killed; `minidock stats <id>` prints current vs. max for memory and pids
from the real cgroup files.

**Deep-dive:** [cgroups](docs/02-cgroups.md)

---

## Phase 3 — Lifecycle (stop, signals, detach, logs)

**Goal:** Make minidock a real *runtime* you can manage, not just a one-shot launcher. Today `run` is
foreground and blocks until the process exits. Add stop/kill, accurate status tracking, detached runs,
and log capture.

**Files to touch:** [`internal/container/run_linux.go`](internal/container/run_linux.go),
[`internal/state/state.go`](internal/state/state.go),
[`internal/cli/commands.go`](internal/cli/commands.go).

- [ ] **Add `minidock stop <id>` / `kill <id>`.** A **signal** is a small message the kernel delivers to a
      process; `SIGTERM` asks it to shut down gracefully, `SIGKILL` forces it. Send the signal to the
      container's stored `Pid` (from the `Container` record). `stop` should try `SIGTERM`, wait briefly,
      then escalate to `SIGKILL`.
      *Hint:* `syscall.Kill(pid, syscall.SIGTERM)`. Because the container is PID 1 in its own namespace,
      mind that PID 1 ignores signals that have no handler — `SIGKILL` always works.
- [ ] **Track running vs. stopped accurately.** Right now status is set around `cmd.Wait()`. Make sure a
      crashed/killed container ends up `stopped` with the right `ExitCode`, and that a stale `running`
      record (e.g. after a host reboot) can be reconciled by checking whether `Pid` is still alive.
- [ ] **Detached runs: `run -d`.** Add a `-d/--detach` flag so `run` returns immediately and the container
      keeps running in the background. The tricky part is that today the parent process *is* the
      supervisor (it holds the pipe and calls `cmd.Wait`). For detach you'll need the parent to hand off /
      double-fork or re-exec a tiny supervisor that survives the CLI exiting. Start simple: print the id
      and exit, leaving the child running; reconcile state lazily in `ps`.
- [ ] **Improve logs: `minidock logs <id>`.** The daemon already redirects each container's stdout/stderr to
      `~/.minidock/containers/<id>/container.log` (`paths.ContainerLog`), and `logs -f` streams it. Make it
      better: add timestamps, a `--tail N` option, or separate the stdout and stderr streams.

**Acceptance criteria:** `minidock stop <id>` cleanly terminates a running container and `ps` flips it to
`stopped`; `run -d` returns to your prompt with the container still alive; `minidock logs <id>` shows what
the container printed.

**Deep-dive:** [the re-exec trick & PID 1](docs/04-the-reexec-trick.md) ·
[state & the store](ARCHITECTURE.md)

---

## Phase 4 — Filesystem depth (overlay, whiteouts, volumes, diff)

**Goal:** Finish the storage story. Today `extractTar` **skips** hardlinks, device nodes, and OverlayFS
whiteouts (the `.wh.` files Docker uses to mark a file as *deleted* in an upper layer). Implement them,
add volumes (bind mounts), and add a `diff` command.

A quick refresher: minidock stacks image layers with **OverlayFS**, a union filesystem. Read-only image
layers are the **lowerdir**s; a per-container writable **upperdir** sits on top; the container sees the
combined result as **merged** (its `/`). See `internal/storage/rootfs_linux.go`.

**Files to touch:** [`internal/image/store.go`](internal/image/store.go) (`extractTar`),
[`internal/storage/rootfs_linux.go`](internal/storage/rootfs_linux.go),
[`internal/container/run_linux.go`](internal/container/run_linux.go).

- [ ] **Handle OverlayFS whiteouts in `extractTar`.** When a layer deletes a file, the tar contains a
      `.wh.<name>` entry. Since minidock stores layers **already extracted** and stacks them with
      OverlayFS, translate a `.wh.<name>` into the overlay convention (a character device with major/minor
      `0,0` named `<name>`) so the lower file disappears. Also handle the opaque-dir marker `.wh..wh..opq`.
- [ ] **Handle hardlinks.** A tar hardlink entry points at a `Linkname` already extracted earlier in the
      same layer; create an actual hardlink (`os.Link`) to that target. Watch the path-traversal guard —
      reuse the same "stay inside the layer dir" check the symlink/dir code already uses (the "tar slip"
      defense).
- [ ] **Handle device nodes.** Character/block devices need `mknod` with the tar header's major/minor.
      This requires root; gate it and fail gracefully if unprivileged.
- [ ] **Add volumes / bind mounts: `run -v host:container`.** A **bind mount** makes a host directory
      appear at a path inside the container. After `pivotInto`, bind-mount the host source onto the target
      inside the new root (`syscall.Mount(src, dst, "", MS_BIND, "")`). Decide read-only (`MS_RDONLY` via a
      remount) vs. read-write. This touches the `Child()` sequence in `run_linux.go` and probably a new
      field on `Spec`.
- [ ] **Add `minidock diff <id>`.** With OverlayFS, every change a container made lives in its
      **upperdir** (`~/.minidock/containers/<id>/rootfs/upper/`). Walk it and print added/changed (`A`/`C`) and, by
      detecting whiteout device nodes, deleted (`D`) paths — exactly like `docker diff`.

**Acceptance criteria:** A multi-layer image where an upper layer deletes a lower-layer file shows the file
*gone* in the container (whiteout works); hardlinks and device nodes extract without the old "skipped"
TODO; `run -v` exposes a host dir inside the container; `minidock diff <id>` lists what changed.

**Deep-dive:** [images & layers](docs/03-filesystem-and-images.md) ·
[rootfs, OverlayFS & pivot_root](docs/03-filesystem-and-images.md)

---

## Phase 5 — exec (enter a running container)

**Goal:** Implement `minidock exec <id> <cmd>` — run a new process *inside* an already-running container's
namespaces, like `docker exec`. This is currently a headline TODO.

The mechanism is **setns**: every namespace a process belongs to is exposed as a file under
`/proc/<pid>/ns/` (`ns/mnt`, `ns/pid`, `ns/uts`, `ns/net`, `ns/ipc`, …). Open those files for the
container's PID and call `setns(2)` to join each one, then `exec` your command.

**Files to touch:** [`internal/cli/commands.go`](internal/cli/commands.go),
[`internal/container/run_linux.go`](internal/container/run_linux.go) (and likely a new
`exec_linux.go` plus a `!linux` stub).

- [ ] **Look up the target.** From the `Container` record get the `Pid`; confirm `Status == running`.
- [ ] **Join the namespaces.** For each of `/proc/<pid>/ns/{uts,ipc,net,mnt,pid}`, open the file and
      `setns` into it. **Order matters:** join `mnt` carefully and remember that joining the **PID**
      namespace only affects *children* — so after `setns(pid_ns)` you must **fork**, and the *child* lands
      inside; the new process becomes a sibling of PID 1, not PID 1 itself.
- [ ] **Re-exec pattern again.** Mirror the existing `/proc/self/exe "__child"` trick: add an
      `__exec` (or similar) hook in `main.go`/`cli` that does the setns+fork+exec dance, so you can use Go
      cleanly despite the fork requirement.
      *Hint:* Go's runtime is multithreaded and `setns(CLONE_NEWNS)` is per-thread — do the namespace
      joining in a tightly controlled re-exec'd helper, not in the middle of a goroutine-heavy process.
      This is exactly why `Spawn` re-execs `/proc/self/exe` instead of calling `clone` in-process.

**Acceptance criteria:** With a container running `/bin/sh`, in another terminal
`sudo ./bin/minidock exec <id> ps -ef` shows the *container's* process list (your `sh` as PID 1), and
`exec <id> hostname` prints the container's hostname — proof you entered its namespaces.

**Deep-dive:** [namespaces](docs/01-namespaces.md) ·
[the re-exec trick & PID 1](docs/04-the-reexec-trick.md)

---

## Phase 6 — Build & registry (RUN, pull, layer GC)

**Goal:** Make minidock build and fetch images like Docker. Three big pieces: implement Minifile `RUN`,
implement `pull` against an OCI registry, and add layer garbage collection.

Today `internal/image/build.go` understands `FROM` (inherit base layers/cmd/env), `COPY <src> <dst>`
(into one new top layer), `ENV KEY=VALUE`, and `CMD <cmd...>`. **`RUN` deliberately returns an error**
pointing at the docs. And `pull` is a stub.

**Files to touch:** [`internal/image/build.go`](internal/image/build.go),
[`internal/image/store.go`](internal/image/store.go), new registry code (e.g.
`internal/registry/registry.go`), [`internal/cli/commands.go`](internal/cli/commands.go).

- [ ] **Implement Minifile `RUN <cmd>`.** This is the big one: a `RUN` runs a command *inside a throwaway
      container* on top of the layers built so far, then **snapshots the result as a new layer**. Concretely:
      prepare a rootfs from the current layers + a fresh scratch upper (reuse
      `storage.PrepareRootfs`), run the command in a container (reuse `container.Spawn` with a `Spec`, then
      `proc.Wait()`),
      then package the **upperdir** as the new layer's content (tar it, content-address it, append to the
      image's layer list). This ties together Phases 2–4, which is why it's late in the roadmap.
- [ ] **Implement `minidock pull <repo:tag>` against an OCI registry.** The OCI distribution protocol, in
      order:
      - [ ] **Token auth** — hit the registry, read the `WWW-Authenticate` challenge, fetch a bearer token
            from the auth server.
      - [ ] **Manifest** — `GET /v2/<name>/manifests/<tag>` with the right `Accept` header; parse the JSON
            for the config digest and the ordered list of layer digests.
      - [ ] **Blob download** — `GET /v2/<name>/blobs/<digest>` for each layer; verify the sha256 digest;
            feed each gzip'd tar through the existing `extractTar` to produce an extracted layer dir.
      - [ ] Record the image in the catalogue exactly as `import` does, so `run` works afterward.
- [ ] **Layer garbage collection: `minidock gc`.** Layers are content-addressed and shared between images.
      Walk `images/index.json`, build the set of referenced layer ids, and delete any `layers/<id>/`
      directory (and stale `containers/<id>/rootfs/`) not referenced by any image or running container. Be careful
      not to delete a layer an in-flight build still needs.

**Acceptance criteria:** A Minifile with a `RUN` line builds successfully and the change it made is present
when you `run` the image; `minidock pull alpine:latest` from a real registry produces a runnable image
without `import`; `minidock gc` reclaims unreferenced layers and leaves referenced ones intact.

**Deep-dive:** [images & layers](docs/03-filesystem-and-images.md) ·
[building images (Minifile)](docs/06-build-and-registry.md)

---

## Phase 7 — Networking (bridge, veth, NAT, port publishing)

**Goal:** Give containers real network connectivity. Today `network_linux.go` only does
`SetupLoopback()` — it brings `lo` up inside the container with the `ip` tool, best-effort. Everything
else (bridge/veth/NAT) is a big TODO documented right in that file; follow its recipe.

The standard setup: a host **bridge** (a virtual switch, e.g. `minidock0`); a **veth pair** (a virtual
ethernet "cable" with two ends) per container — one end on the bridge, the other moved into the
container's network namespace; an address on each; a default route; and **NAT** (iptables masquerade) so
container traffic can reach the outside world through the host.

**Files to touch:** [`internal/network/network_linux.go`](internal/network/network_linux.go),
[`internal/container/run_linux.go`](internal/container/run_linux.go),
[`internal/cli/commands.go`](internal/cli/commands.go).

- [ ] **Create/ensure the bridge** `minidock0` on the host with an address (e.g. `10.66.0.1/24`), up.
- [ ] **Create a veth pair**, attach the host end to the bridge, and move the peer end into the
      container's network namespace (you have the child PID; `ip link set <peer> netns <pid>` or the
      netlink equivalent). This must happen after the child has a netns but before it `exec`s — coordinate
      via the existing fd-3 sync pipe.
- [ ] **Address & route inside the container** — give the container end an IP in the subnet and a default
      route via `10.66.0.1`. Keep `SetupLoopback` for `lo`.
- [ ] **NAT for egress** — add an iptables `MASQUERADE` rule for the subnet on the host's outbound
      interface so the container can reach the internet; enable IP forwarding.
- [ ] **`run --publish hostPort:containerPort`** — add a DNAT rule mapping a host port to the container's
      address/port so services inside are reachable from the host.

**Acceptance criteria:** From inside a container you can `ping 10.66.0.1` (the bridge) and reach an
external address; with `--publish 8080:80` a server inside the container answers on the host's `:8080`.

**Deep-dive:** [networking](docs/05-networking.md)

---

## Phase 8 — Hardening (rootless, capabilities, seccomp, read-only root)

**Goal:** Make minidock safer and closer to a production runtime. Everything so far runs as **root** with
full capabilities — fine for learning, not for trust boundaries.

**Files to touch:** [`internal/container/run_linux.go`](internal/container/run_linux.go),
[`internal/spec/spec.go`](internal/spec/spec.go),
[`internal/cli/commands.go`](internal/cli/commands.go).

- [ ] **User namespaces (rootless).** Add `CLONE_NEWUSER` and a `UidMappings`/`GidMappings` in
      `SysProcAttr` so root *inside* the container maps to your unprivileged host user. This is the single
      biggest security win — a container "root" is then just you. Expect to debug ownership and the
      interaction with cgroups/mounts; it's fiddly, which is why it's last.
- [ ] **Drop capabilities.** A **capability** is a slice of root's power (e.g. `CAP_NET_ADMIN`,
      `CAP_SYS_ADMIN`). Drop everything the workload doesn't need before `syscall.Exec` in `Child()`, so a
      compromised process can't, say, load kernel modules.
- [ ] **seccomp filter.** **seccomp** ("secure computing") restricts which *syscalls* a process may make.
      Install a default-deny-ish allowlist (a `libseccomp`/BPF filter) before `Exec` to shrink the kernel
      attack surface.
- [ ] **Read-only rootfs: `run --read-only`.** Mount the merged root read-only (remount `MS_RDONLY`) so
      the image can't be modified; pair it with `-v`/tmpfs for the few writable paths an app needs.

**Acceptance criteria:** A container started rootless shows `uid=0` inside but is owned by your
unprivileged user on the host; dropped capabilities make a privileged operation (e.g. `mount`) fail
inside; `--read-only` makes `touch /x` fail with EROFS.

**Deep-dive:** [hardening terms in the glossary](docs/07-glossary.md) · [namespaces](docs/01-namespaces.md)

---

## Where to go from here

Once you've worked through these phases you'll have re-derived most of what a real container runtime does.
Good directions beyond the roadmap: image signing/verification, an OCI-compliant `config.json` and a
proper bundle layout, checkpoints/restore (CRIU), and a daemon + API.

See the [README](README.md) for the project overview and the [ARCHITECTURE](ARCHITECTURE.md) doc for how
the pieces fit together.

---

## Good external references

- **Linux man pages** — the source of truth:
  - `namespaces(7)`, `user_namespaces(7)`, `pid_namespaces(7)`, `network_namespaces(7)`
  - `cgroups(7)` (and the kernel `Documentation/admin-guide/cgroup-v2.rst`)
  - `clone(2)`, `unshare(2)`, `setns(2)`, `pivot_root(2)`, `mount(2)`
  - `capabilities(7)`, `seccomp(2)`, `user_namespaces(7)`
  - `overlayfs` — the kernel `Documentation/filesystems/overlayfs.rst`
  - `ip(8)`, `ip-netns(8)`, `veth(4)`, `iptables(8)` for Phase 7
- **OCI specs** — the Open Container Initiative *runtime*, *image*, and *distribution* specifications
  (the last one is the registry protocol you implement in Phase 6).
- **Go** — the `os/exec`, `syscall`, and `golang.org/x/sys/unix` package docs for `SysProcAttr`,
  `Cloneflags`, `Unshareflags`, `Sethostname`, `Mount`, and `PivotRoot`.
- **"containers from scratch" talks/tutorials** — many walk the same `clone`+namespaces+cgroups path
  minidock takes; watching one after Phase 1 cements the model.
