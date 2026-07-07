# 06 — Building Images and Talking to Registries

So far you have *run* containers. This chapter is about where the
**images** come from: how minidock builds them locally with a tiny
`Minifile`, and how a real container engine *pulls* them over the network
from a **registry** like Docker Hub.

Both topics share one big idea you have already met: an **image is a stack
of layers**. Building adds a layer on top. Pulling downloads the layers
someone else built. Once you internalize "image = ordered list of layers",
both halves of this chapter become variations on the same theme.

> **Where to run things.** Building images and the CLI (`build`, `images`,
> `import`) work fine on Windows — they are just file and tar operations.
> Actually *running* a container (which the future `RUN` instruction needs)
> requires Linux namespaces, so anything that runs a container must happen
> in **WSL2** with `sudo`. See [README](../README.md) for the WSL2 setup.

---

## Part 1 — Building images

### What "a layer" actually is in minidock

A **layer** is just an extracted directory of files under
`~/.minidock/layers/<id>/`. There is no fancy archive format on disk — a
layer is a plain folder tree. An **image** (see
[`internal/image/image.go`](../internal/image/image.go)) is a small JSON
record:

```go
type Image struct {
    ID        string
    Repo      string
    Tag       string
    Layers    []string // ordered: bottom -> top
    Cmd       []string
    Env       []string
    CreatedAt time.Time
}
```

`Layers` is the ordered list of layer ids, **bottom first, top last**. When
you run the container, the engine hands those directories to OverlayFS so
they appear merged as one root filesystem — see
[storage and OverlayFS](03-filesystem-and-images.md). The image also remembers a
default `Cmd` and `Env` so `minidock run alpine:latest` knows what to launch
if you don't supply a command.

Layer ids are **content-addressed**: the id is the first 32 hex characters
of the SHA-256 of the original layer tarball. Same bytes in, same id out.
That property is what makes caching and deduplication possible — two images
that share a base layer literally point at the *same* directory on disk.

### The Minifile: a deliberately tiny Dockerfile

[`internal/image/build.go`](../internal/image/build.go) implements
`Build(minifile, contextDir, ref)`. A **Minifile** is a teaching-sized
subset of a Dockerfile. It understands exactly four instructions:

| Instruction          | What it does                                                        |
|----------------------|---------------------------------------------------------------------|
| `FROM repo:tag`      | Inherit a base image: copy its layer list, default `Cmd`, and `Env`.|
| `COPY <src> <dst>`   | Copy files from the build context into **one new top layer**.       |
| `ENV KEY=VALUE`      | Set/append an environment variable on the resulting image.          |
| `CMD <cmd...>`       | Set the default command the image runs.                             |

A minimal example:

```dockerfile
FROM alpine:latest
COPY ./hello.sh /usr/local/bin/hello.sh
ENV GREETING=hi
CMD /usr/local/bin/hello.sh
```

Build it (the `-t` names the result, the trailing `.` is the **build
context** — the directory `COPY` reads from):

```bash
./bin/minidock build -t hello:latest -f Minifile .
```

The `-f` flag is optional; it defaults to a file named `Minifile` in the
context directory.

### How `Build()` stacks a new top layer

Conceptually `Build()` does this:

```
FROM alpine:latest   ->  start with alpine's layers:  [base]
COPY hello.sh ...    ->  create ONE new layer with just the copied files:
                         [base, copy-layer]
ENV / CMD            ->  these change image METADATA, not files;
                         no new layer is added
```

Walking through it:

1. **`FROM`** looks up the base image in the image store and seeds the new
   image's `Layers`, `Cmd`, and `Env` from it. If you omit `FROM`, you start
   from an empty stack.
2. **`COPY`** is the only instruction that adds files. All `COPY`s in a
   build are gathered into a single new directory (the new **top layer**),
   then that directory is hashed to produce its content-addressed id and
   recorded under `~/.minidock/layers/<id>/`. The new id is appended to the
   end of `Layers`.
3. **`ENV`** and **`CMD`** only touch metadata — the `Env` slice and `Cmd`
   slice on the `Image`. They do **not** create layers, because they don't
   change any files.

The result is saved into the image catalogue (`images/index.json`) under the
`-t` name. From then on `minidock images` lists it and `minidock run` can
launch it.

```
images/index.json   "hello:latest" -> { Layers:[base, copy], Cmd:[...], Env:[...] }
layers/<base>/      (shared with alpine:latest — not duplicated)
layers/<copy>/      usr/local/bin/hello.sh
```

> **Why "each instruction is conceptually a layer."** In a full Dockerfile,
> *every* instruction (`RUN`, `COPY`, `ADD`, …) produces a layer that records
> "what changed on the filesystem at this step." minidock collapses `COPY`
> into one layer and makes `ENV`/`CMD` metadata-only to keep things simple,
> but the mental model is the same: a build is a sequence of filesystem diffs
> stacked bottom-to-top.

### The missing instruction: `RUN`

Open `build.go` and you'll find that **`RUN` is intentionally not
implemented** — it returns an error pointing you at this chapter. `RUN` is
the headline build TODO, and it's the most interesting one because it forces
build and *run* to meet.

A Dockerfile `RUN apk add curl` means: "execute this command **inside** the
image as it exists so far, and capture whatever files it changed as a new
layer." So to implement `RUN` you need to actually run a throwaway container.

#### Design: `RUN` reuses the engine + OverlayFS

You already have everything you need:

- The **engine** ([`internal/container/run_linux.go`](../internal/container/run_linux.go))
  can run a command in an isolated rootfs.
- **OverlayFS** ([`internal/storage/rootfs_linux.go`](../internal/storage/rootfs_linux.go))
  stacks the layers-so-far as `lowerdir` and gives you a fresh, writable
  `upperdir` for the container.

The crucial trick: **OverlayFS's `upperdir` is exactly the diff you want.**
Everything the `RUN` command writes or modifies lands in `upperdir`, leaving
the read-only lower layers untouched. After the command exits, the contents
of `upperdir` *are* the new layer.

```
   RUN apk add curl
        |
        v
  +-----------------------------+
  | throwaway container         |
  |  rootfs = OverlayFS of:     |
  |    lowerdir = layers so far |  (read-only)
  |    upperdir = scratch/run/  |  (writable  <-- the diff!)
  |    merged   = what RUN sees |
  +-----------------------------+
        |
        | command writes /usr/bin/curl, /etc/apk/... etc.
        v
  upperdir now contains ONLY the changed files
        |
        v
  hash upperdir -> new layer id -> append to Layers
```

A concrete plan to implement it:

1. **Build the OverlayFS** over the layers accumulated so far.
   `PrepareRootfs(layerDirs, containerID)`
   already returns `(mergedPath, cleanup, err)`.
2. **Construct a `Spec`** (see [`internal/spec/spec.go`](../internal/spec/spec.go))
   with `RootfsPath = mergedPath`, `Cmd = ["/bin/sh", "-c", "<the RUN line>"]`,
   and the image's current `Env`. Reuse the inherited `Hostname` or set a
   throwaway one.
3. **Call `container.Spawn(spec, logWriter, logWriter)`**, then `proc.Wait()`
   and check the exit code. A non-zero
   exit means the build step failed — abort the build, just like Docker does.
4. **Snapshot the diff.** The new layer's contents are the `upperdir` of that
   OverlayFS mount. Copy/move `upperdir` into `~/.minidock/layers/`, hash it
   to get a content-addressed id, and **append** that id to `Layers`.
5. **Tear down** the OverlayFS with the `cleanup` func.

This must run on **Linux/WSL2 with root**, because step 3 spins up a real
container with namespaces and (optionally) cgroups.

> **Watch out:** OverlayFS records deletions as *whiteout* files in the
> upperdir (e.g. a character-device `0:0` or a `.wh.` marker depending on
> driver). minidock's `extractTar` currently **skips** `.wh.` whiteouts (a
> documented TODO). A faithful `RUN` that deletes files would need to encode
> those deletions in the new layer. For a first version, a `RUN` that only
> *adds* and *modifies* files (like installing a package) is a perfectly good
> milestone.

### Build cache: skip a step if nothing changed

Real Docker is fast on rebuilds because of the **build cache**: if an
instruction and its inputs are identical to a previous build, it reuses the
existing layer instead of redoing the work.

minidock's content-addressing gives you the hook for free. Because a layer
id is `sha256(inputs)`, you can cache by *predicting the id before doing the
work*:

- For **`COPY`**, the inputs are the source file bytes plus the destination
  path. Hash those; if a layer with that id already exists under
  `layers/<id>/`, skip the copy and just append the existing id.
- For **`RUN`**, the inputs are the parent layer stack plus the exact command
  string. Hash `(parent-image-id + "RUN " + command)`; if that derived id is
  already a known layer, skip running the container entirely and reuse it.

```
cache key for a step = hash(previous layers + this instruction's text + its file inputs)
   already on disk?  -> reuse layer, skip the work        (CACHE HIT)
   not on disk?      -> do the work, store layer under that id  (CACHE MISS)
```

This is exactly why Dockerfile authors put rarely-changing steps (like
`COPY package.json` + `RUN install deps`) *above* frequently-changing steps
(`COPY . .`): a cache miss invalidates every step *after* it, so you want the
volatile steps last.

---

## Part 2 — Registries: `pull` and `push`

### What minidock does today: import a local tarball

minidock has **no registry client yet**. Both `pull` and `push` are TODOs in
the CLI ([`internal/cli/commands.go`](../internal/cli/commands.go)). Instead,
the way you get an image *into* minidock today is **`import`**, which is
minidock's stand-in for `docker pull`:

```bash
# Inside WSL2, with root:
sudo ./bin/minidock import alpine-minirootfs-3.20.0-x86_64.tar.gz alpine:latest
```

`import <tar> <repo:tag>` takes a **local** root-filesystem tarball you
already downloaded, runs it through `ImportRootfs`
([`internal/image/store.go`](../internal/image/store.go)), which extracts it
into a single content-addressed layer and registers it as `alpine:latest`.
No network, no protocol — just untar a file you fetched by hand. The Alpine
"minirootfs" tarballs from
`dl-cdn.alpinelinux.org/alpine/latest-stable/releases/x86_64/` are perfect
for this because they are literally a whole tiny Linux userland in one tar.

That's the **current path**, and `scripts/setup-wsl.sh` automates the
download + import for you.

The downside is obvious: you can't say `minidock run nginx:latest` and have
it appear from the internet. That's what a registry client buys you.

### What a registry actually is: the OCI distribution protocol

A container registry (Docker Hub, GitHub Container Registry, Quay, …) speaks
the **OCI Distribution Specification** — a plain HTTP API rooted at `/v2/`.
You only need four ideas:

1. **Manifest** — a small JSON document describing one image: it lists the
   **config** blob and the ordered **layer** blobs, each identified by a
   **digest** (`sha256:...`). Think of it as the image's table of contents.
2. **Blob** — an opaque content-addressed file, named by its digest. Layers
   are blobs (gzipped tarballs); the image config is also a blob.
3. **Digest = content address.** A blob's name *is* the sha256 of its bytes,
   so after you download a blob you can (and must) re-hash it and check it
   matches. This is the same content-addressing idea minidock already uses
   for layer ids.
4. **Token auth.** Public images still require a short-lived **bearer
   token** from an auth server. The registry tells you where to get one.

The endpoints you care about for a read-only `pull`:

```
GET /v2/                                  -> is this a registry? (often 401 with auth hint)
GET /v2/<name>/manifests/<tag>            -> the image manifest (by tag or digest)
GET /v2/<name>/blobs/<digest>             -> one blob (config or a layer)
```

### A concrete plan: `pull docker.io/library/alpine:latest`

Here is the exact sequence to fetch Alpine from Docker Hub. Docker Hub splits
its hosts: the **registry** is `registry-1.docker.io`, and the **auth
server** is `auth.docker.io`. The image `alpine` is really
`library/alpine` (the `library/` namespace is Docker's default for official
images).

**Step 1 — Get a token.** Hit the registry's manifest endpoint
unauthenticated; it replies `401` with a `WWW-Authenticate` header telling
you the auth realm, service, and scope. For Docker Hub it resolves to:

```
GET https://auth.docker.io/token
      ?service=registry.docker.io
      &scope=repository:library/alpine:pull
```

The JSON response contains `{"token": "..."}`. Send it on every following
request as `Authorization: Bearer <token>`.

**Step 2 — Get the manifest.**

```
GET https://registry-1.docker.io/v2/library/alpine/manifests/latest
Authorization: Bearer <token>
Accept: application/vnd.oci.image.manifest.v1+json,
        application/vnd.docker.distribution.manifest.v2+json
```

The `Accept` header matters. For multi-architecture images you may first get
a **manifest list** (a.k.a. image index) that maps `os/arch` → a per-arch
manifest digest; pick the entry for `linux/amd64` and `GET` *that* digest to
land on the real manifest. The real manifest looks like:

```json
{
  "config": { "digest": "sha256:aaaa...", "mediaType": "...image.config..." },
  "layers": [
    { "digest": "sha256:bbbb...", "mediaType": "...tar+gzip", "size": 3400000 }
  ]
}
```

**Step 3 — Download and verify each blob.** For every entry in `layers`
(and the `config`):

```
GET https://registry-1.docker.io/v2/library/alpine/blobs/sha256:bbbb...
Authorization: Bearer <token>
```

Registries usually answer with a `307` redirect to a CDN; follow it. As you
stream the bytes, compute their sha256 and **assert it equals the digest** in
the manifest. If it doesn't, throw the blob away — the download is corrupt or
tampered.

**Step 4 — Extract in order and register.** Each layer blob is a gzipped tar.
Decompress and run it through the same `extractTar` minidock already uses for
`import`, into a new directory under `layers/`. Do this **in manifest order,
bottom layer first**, so files in higher layers correctly overlay lower ones.
Then build an `Image` record whose `Layers` is that ordered id list, copy the
default `Cmd`/`Env` out of the **config** blob, and save it to
`images/index.json`. At that point `minidock run alpine:latest` just works.

```
+------------------+      +-------------------+      +------------------+
|  GET token       | ---> |  GET manifest     | ---> |  for each layer: |
| auth.docker.io   |      | registry-1.docker |      |   GET blob       |
+------------------+      +-------------------+      |   verify sha256  |
                                                     |   gunzip+untar   |
                                                     |   -> layers/<id> |
                                                     +------------------+
                                                              |
                                                              v
                                                     save Image to index.json
```

Notice how much this mirrors `import`: the *only* new parts are the HTTP
calls and the sha256 verification. The extraction step is code you already
have. That's the lesson — `pull` is `import` with a network in front of it.

**`push`** is the same protocol in reverse (`POST`/`PUT /v2/.../blobs/uploads`
then `PUT .../manifests/<tag>`), plus write-scoped tokens and credentials. It
is a worthwhile but bigger TODO; start with read-only `pull`.

---

## Exercises

1. **Implement `RUN`.** Wire up the plan above: build an OverlayFS over the
   layers-so-far, run the command with `container.Spawn` + `proc.Wait()`, snapshot the
   `upperdir` as a new content-addressed layer, and append it. Start with a
   `RUN` that only *adds* files (`RUN apk add --no-cache curl` in an
   alpine-based Minifile). Verify with
   `sudo ./bin/minidock run yourimage:latest curl --version`.

2. **Implement a read-only `pull`.** Make `minidock pull docker.io/library/alpine:latest`
   work end-to-end: token from `auth.docker.io`, manifest from
   `registry-1.docker.io`, verified blobs, extract in order, register the
   image. Then confirm `minidock images` lists it and you can `run` it
   *without* a manual `import`.

3. **Add layer garbage collection.** Write `minidock rmi` cleanup (or a `gc`
   command) that scans every image's `Layers`, builds the set of
   still-referenced layer ids, and deletes any directory under `layers/`
   that no image points at. (Be careful: layers are shared between images by
   content address — only delete a layer when *no* image references it.)

4. **Add a build cache.** Before doing a `COPY` or `RUN`, compute the layer
   id its inputs *would* produce and check `layers/<id>/`. On a hit, skip the
   work and reuse the layer. Prove it by rebuilding an unchanged Minifile and
   watching the second build do no work.

---

## Further reading

- **OCI Image Specification** — image manifest, config, layer media types:
  <https://github.com/opencontainers/image-spec>
- **OCI Distribution Specification** — the `/v2/` registry API:
  <https://github.com/opencontainers/distribution-spec>
- **Dockerfile reference** — the full instruction set minidock's Minifile is
  a subset of: <https://docs.docker.com/reference/dockerfile/>
- Sibling docs: [storage / OverlayFS](03-filesystem-and-images.md),
  [the run engine](04-the-reexec-trick.md), and the project
  [README](../README.md), [ARCHITECTURE](../ARCHITECTURE.md), and
  [TODO](../TODO.md).
