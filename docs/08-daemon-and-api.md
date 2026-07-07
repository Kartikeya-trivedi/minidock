# 08 - The Daemon and the REST API

This chapter is a deep dive into the **client/daemon split**: why minidock has two
programs instead of one, how they talk to each other over a socket, and what every
API route does. By the end you'll be able to call the API with `curl` and even add
your own endpoint.

If you haven't yet, skim [00-overview.md](00-overview.md) and the
[architecture](../ARCHITECTURE.md) doc first. This chapter pairs closely with
[09-supervision-and-lifecycle.md](09-supervision-and-lifecycle.md) (what happens
*after* a container starts) and [04-the-reexec-trick.md](04-the-reexec-trick.md)
(the `__child` re-exec hook mentioned below).

A quick word on jargon so we only define it once:

- **Daemon**: a long-running background program. Here it's `minidockd`, the *engine*
  that actually owns your images and containers.
- **Client**: a short-lived program you run from the terminal. Here it's `minidock`,
  the CLI. It just sends a request and prints the reply.
- **REST API**: a set of HTTP routes (method + path) the daemon answers. "REST" just
  means "we model things as resources you GET/POST."
- **Socket**: the channel the client and daemon speak HTTP over. On Linux it's a file
  (a *unix domain socket*); elsewhere it's a local TCP port.

---

## 1. Why a daemon at all?

Imagine minidock were a single program with no daemon - the **old single-shot CLI**
model. You'd type `minidock run alpine /bin/sh`, the program would set up namespaces,
launch the container, and... then what? The moment that command exits, the process
that owns the container is gone. There's nobody left to answer `minidock ps`, nobody
to tail logs, nobody to stop the container later. Each command would be an island.

The **engine** model fixes this by splitting responsibilities:

1. **Containers must outlive the CLI command.** You run `minidock run -d alpine` and
   get your prompt back, but the container keeps running. That's only possible if a
   *separate* long-lived process is supervising it. That process is `minidockd`.

2. **One owner for shared state.** Images and containers are shared resources. If two
   `minidock` invocations both tried to write `~/.minidock/...` directly, they'd race
   each other. Instead, the daemon is the single writer; clients ask it to make
   changes. (See the `mu sync.Mutex` on the `Daemon` struct.)

3. **Multiple clients.** `minidock ps`, `minidock logs`, and `minidock stop` can all
   talk to the same daemon at the same time, about the same containers.

4. **A stable API.** Because the boundary is HTTP, anything that speaks HTTP can drive
   the engine - the CLI, a script, `curl`, a future web UI. The CLI is just *one*
   client.

This is exactly how real Docker is structured: `docker` (the CLI) talks to `dockerd`
(the daemon). minidock folds together what Docker splits across `dockerd`,
`containerd`, and `runc`, but the client/daemon idea is the same.

---

## 2. The two binaries

minidock builds **two** programs from one Go module:

| Binary      | Source                  | Role                                              |
|-------------|-------------------------|---------------------------------------------------|
| `minidock`  | `cmd/minidock/main.go`  | CLI **client**. Sends HTTP requests, prints replies. |
| `minidockd` | `cmd/minidockd/main.go` | **Daemon** (engine). Owns images + containers, serves the API. |

Both build on Windows and cross-compile to Linux. The CLI works everywhere because all
it does is speak HTTP. The daemon also builds everywhere, but actually *running* a
container needs Linux (or WSL2 on Windows) and root - see [09](09-supervision-and-lifecycle.md).

### The hidden `__child` hook lives in the daemon

Here is a detail that surprises people. `minidockd`'s `main` does **two** different
jobs depending on its first argument:

```go
// cmd/minidockd/main.go (shape)
if os.Args[1] == "__child" {
    container.Child()      // we are the re-exec target inside a new container
} else {
    daemon.New().Serve()   // we are the engine, serving the API
}
```

Why does the *daemon* carry this hook and not the client? Because the container
runtime launches a child by re-executing **`/proc/self/exe`** - that is, *itself*. The
process that calls `Spawn` is the daemon, so `/proc/self/exe` resolves to `minidockd`.
When the kernel re-runs that binary inside the new namespaces, it passes the magic
`__child` argument, and `minidockd` recognizes it and becomes the container's PID 1
instead of serving the API. The CLI never does this, so `minidock` has **no** `__child`
hook. The full story is in [04-the-reexec-trick.md](04-the-reexec-trick.md).

---

## 3. The socket: how client and daemon connect

The client and daemon always speak **HTTP**, but *where* they speak it depends on the
platform (`internal/api/dial_*.go`).

### Linux: a unix domain socket

On Linux the daemon listens on a **unix domain socket** - a special file on disk that
acts like a network connection but stays on the local machine. minidock uses:

```
~/.minidock/minidock.sock
```

This mirrors `dockerd`, which listens on `/var/run/docker.sock`.

There's a neat trick here. The Go `http.Client` wants to talk to a *host*, but a unix
socket has no host. So we lie to it politely: the base URL host is the placeholder
`http://unix`, and we override how connections are dialed:

```go
// internal/api/dial_linux.go (shape)
transport := &http.Transport{
    DialContext: func(ctx context.Context, _network, _addr string) (net.Conn, error) {
        // ignore the fake "unix" host; dial the real socket file instead
        var d net.Dialer
        return d.DialContext(ctx, "unix", socketPath)
    },
}
```

```go
// internal/api/client.go (shape)
// baseURL is the placeholder "http://unix" on Linux.
// The Transport above quietly redirects every request to the socket file,
// but the HTTP request line still looks normal: GET /version HTTP/1.1
resp, err := client.Get(baseURL + "/version")
```

So: **the request travels over a file, but it's still ordinary HTTP.** That's why you
can later poke the same socket with `curl --unix-socket` (see Try it yourself).

### Non-Linux: local TCP

On Windows and macOS there's no native unix-socket story we rely on, so the daemon
listens on **local TCP** instead:

```
127.0.0.1:2475      // api.DefaultTCP ; base URL "http://127.0.0.1:2475"
```

`127.0.0.1` means "this machine only," so the daemon isn't exposed to your network.
This is what makes the API smoke-testable on Windows even though you can't actually
launch a Linux container there.

The API version is `api.APIVersion = "1.0"` in both cases.

```
            speaks HTTP over...
  Linux:    ~/.minidock/minidock.sock   (unix socket, base host "http://unix")
  Windows:  127.0.0.1:2475              (local TCP,   base host "http://127.0.0.1:2475")
  macOS:    127.0.0.1:2475              (local TCP)
```

---

## 4. API reference

The daemon's routes are registered on a Go 1.22 `http.ServeMux` using the new
`"METHOD /path/{id}"` pattern syntax (`internal/daemon/daemon.go`). Path parameters
are read with `r.PathValue("id")`, and a small `logRequests` middleware prints
`METHOD /path` for every call.

Every route below is exactly what the engine exposes - no more, no less.

| Method | Path                            | Request body                                                       | Success response |
|--------|---------------------------------|--------------------------------------------------------------------|------------------|
| GET    | `/_ping`                        | -                                                                  | `{"status":"ok"}` |
| GET    | `/version`                      | -                                                                  | `VersionResponse{server, api_version, os, arch, go}` |
| GET    | `/images/json`                  | -                                                                  | `[]ImageSummary{id, repo, tag, layers, created}` |
| POST   | `/images/import`                | `ImageImportRequest{tar_path, ref, cmd}`                           | `ImageSummary` (201) |
| POST   | `/images/build`                 | `ImageBuildRequest{minifile, context, tag}`                        | `BuildResponse{id, ref, steps}` |
| POST   | `/images/remove`                | `ImageRemoveRequest{ref}`                                          | - |
| GET    | `/containers/json`              | -                                                                  | `[]ContainerSummary{id, name, image, command, pid, status, exit_code, created}` |
| POST   | `/containers/create`            | `ContainerCreateRequest{image, cmd, name, hostname, env, resources}` | `IDResponse{id}` (201) |
| POST   | `/containers/{id}/start`        | -                                                                  | - |
| POST   | `/containers/{id}/stop`         | `StopRequest{timeout_seconds}`                                     | - |
| POST   | `/containers/{id}/kill`         | `KillRequest{signal}`                                              | - |
| GET    | `/containers/{id}/json`         | -                                                                  | `ContainerInspect` (summary + `hostname, env, resources`) |
| GET    | `/containers/{id}/logs?follow=1`| -                                                                  | `octet-stream` of captured output (tails until the container stops if `follow`) |
| POST   | `/containers/{id}/exec`         | `ExecRequest{cmd}`                                                 | `octet-stream` of the command's output |
| POST   | `/containers/{id}/remove`       | -                                                                  | - |

A few cross-cutting rules:

- **`{id}` accepts a prefix.** You don't have to type the whole container id; a unique
  *id-prefix* is enough. The daemon's `resolve()` helper expands it to the full id.
- **`octet-stream`** means a raw byte stream rather than JSON - used for logs and exec
  output so it can flow as it's produced.
- The `follow=1` query parameter on `/logs` makes the daemon keep streaming until the
  container leaves its `running` map (see [09](09-supervision-and-lifecycle.md)).

---

## 5. Request flow: `minidock run -d alpine /bin/sh`

`run` is not a single API call - it's the CLI orchestrating two of them. With `-d`
("detached"), the CLI just kicks the container off and returns. Without `-d`
(foreground), it additionally attaches the log stream.

Here's what happens for `minidock run -d alpine /bin/sh`:

```
 you ──────────────►  minidock (client)            minidockd (daemon)
                          │
   1. POST /containers/create  ──────────────────►  validate, write state.json (status "created")
                          │   ◄────────────── 201 IDResponse{id}
                          │
   2. POST /containers/{id}/start  ───────────────►  startContainer(id):
                          │                            load state, images.Get,
                          │                            PrepareRootfs -> merged rootfs,
                          │                            open container.log,
                          │                            build spec, container.Spawn(...),
                          │                            state -> running + pid,
                          │                            launch supervisor goroutine
                          │   ◄────────────── 2xx
                          │
   3. print the id, exit (detached)
```

For a **foreground** run (no `-d`) the CLI does steps 1 and 2 exactly the same, then
adds a third step:

```
   3'. GET /containers/{id}/logs?follow=1  ────────►  stream container.log until it stops
                          │   ◄────────────── octet-stream (live output)
                          │
   4'. exit with the container's exit code
```

So "foreground run" is literally **create + start + attach the log stream**, and the
CLI exits with whatever exit code the container produced. The heavy lifting -
preparing the OverlayFS rootfs, spawning the namespaced process, and supervising it -
all happens inside the daemon. Those pieces are documented in
[09-supervision-and-lifecycle.md](09-supervision-and-lifecycle.md).

One Windows note: `import` and `build` resolve their paths to **absolute** before
sending, because the daemon reads those files from *its own* filesystem, not the
client's. (There's no streamed build context yet - that's a [TODO](../TODO.md).)

---

## 6. Error handling

Two layers of errors matter: transport errors (couldn't even reach the daemon) and
API errors (reached it, but the request failed).

### API errors: non-2xx + `ErrorResponse`

When a request fails, the daemon replies with a non-2xx HTTP status and a JSON body:

```json
{ "message": "..." }
```

That's the `ErrorResponse{message}` type. For example, asking to `remove` a container
that is still running is refused by the daemon - the remove handler returns an error
rather than yanking a live container out from under itself. The client reads the
`message` and prints it.

### Transport errors: the friendly `connErr`

If the daemon isn't running at all, the connection itself fails before any HTTP status
exists. Rather than dumping a raw Go dial error, the client prints a friendly message:

```
cannot connect to the minidock daemon at <endpoint>. Is 'minidockd' running?
```

`<endpoint>` is the socket path on Linux or `127.0.0.1:2475` on Windows. This is the
single most common error a new user hits - you forgot to start the daemon. On Linux,
remember the daemon needs root: `sudo minidockd`.

---

## 7. Security note

This is important and easy to overlook.

**Anyone who can talk to the socket can run containers as root.** The daemon spawns
containers with root privileges (it needs them to create namespaces, mount
filesystems, and `pivot_root`). The API has no authentication - it trusts whoever can
reach the socket. So on Linux, write access to `~/.minidock/minidock.sock` is
effectively root access to the machine, because a container can be configured to mount
and read anything.

This is **the same property as Docker's `/var/run/docker.sock`**, which is exactly why
"who is in the `docker` group" is a real security question on production machines.
minidock inherits the same trade-off: convenience now, careful access control later.

On Windows the daemon binds to `127.0.0.1` only, so it isn't reachable from other
machines - but any local process can still talk to it.

---

## 8. Try it yourself

These assume the daemon is running. On Linux: `sudo minidockd` in one terminal.

**1. Ping and version straight from the socket (Linux).** Because the API is just HTTP
over a unix socket, `curl` can speak it directly:

```bash
curl --unix-socket ~/.minidock/minidock.sock http://unix/_ping
curl --unix-socket ~/.minidock/minidock.sock http://unix/version
```

On Windows, hit the TCP endpoint instead:

```bash
curl http://127.0.0.1:2475/version
```

Notice the URL host is the placeholder `unix` on Linux - that's the
`DialContext`-over-unix trick from section 3 in action.

**2. List images and containers as JSON:**

```bash
curl --unix-socket ~/.minidock/minidock.sock http://unix/images/json
curl --unix-socket ~/.minidock/minidock.sock http://unix/containers/json
```

**3. Create a container by hand** (POST with a JSON body), then start it:

```bash
curl --unix-socket ~/.minidock/minidock.sock \
     -X POST http://unix/containers/create \
     -H 'Content-Type: application/json' \
     -d '{"image":"alpine","cmd":["/bin/sh"]}'
# -> {"id":"<some-id>"}

curl --unix-socket ~/.minidock/minidock.sock \
     -X POST http://unix/containers/<prefix>/start
```

Try using just the first few characters of the id for `<prefix>` - the daemon's
`resolve()` will expand it as long as it's unique.

## Exercises

1. **Add a new endpoint.** Wire up `GET /healthz` that returns
   `{"status":"ok","containers":<count>}` where `<count>` is the number of entries in
   the daemon's `running` map. You'll register a pattern on the `ServeMux` in
   `internal/daemon/daemon.go`, take the `mu` mutex while reading `running`, and encode
   a small JSON struct. Then call it with `curl`.

2. **Trace one request end to end.** Run `minidock version` and find where the client
   builds the URL (`internal/api/client.go`), where the daemon registers `/version`,
   and what fills in `VersionResponse{server, api_version, os, arch, go}`.

3. **Trigger the friendly error.** Stop the daemon and run any `minidock` command.
   Confirm you see the `cannot connect to the minidock daemon...` message, then find
   the `connErr` text in the client and reword it.

4. **Refuse-while-running.** Start a container, then try `POST /containers/{id}/remove`
   with `curl`. Read the `ErrorResponse.message` and find the check in the remove
   handler that produced it.

## Further reading

- **Docker Engine API** - the real, much larger version of what you just explored:
  <https://docs.docker.com/reference/api/engine/>
- **OCI Distribution Spec** - the standard for pulling/pushing images from a registry,
  which is the [TODO](../TODO.md) roadmap item behind a future `pull` command:
  <https://github.com/opencontainers/distribution-spec>
- Next: [09-supervision-and-lifecycle.md](09-supervision-and-lifecycle.md) for what the
  daemon does *after* `start`, and [04-the-reexec-trick.md](04-the-reexec-trick.md) for
  the `__child` hook. See also the [README](../README.md) and
  [architecture](../ARCHITECTURE.md) overview.
