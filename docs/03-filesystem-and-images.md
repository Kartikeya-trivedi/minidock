# 03 — Filesystem and Images

Every container needs two things from the storage system:

1. A **root filesystem** (a `/`) that looks like a clean little Linux install,
   not your host machine's `/`.
2. A way to give the container its *own* writable view of that filesystem
   without copying gigabytes of files for each container.

This doc explains how minidock does both. We will cover how the container
swaps its root with `pivot_root`, how **OverlayFS** stacks read-only image
layers under one writable layer, and how minidock's tiny image model
(`import`, layers, `index.json`) works.

> **Reminder (Windows users):** the CLI parts (`images`, `import`, `build`)
> build and run on Windows, but anything that *mounts* a filesystem or
> *pivots* the root needs the Linux kernel. Run those steps in **WSL2** with
> `sudo`. See the [README](../README.md) for setup, or run
> `scripts/setup-wsl.sh`.

---

## Part 1 — Switching the root: `chroot` vs `pivot_root`

When the container child process starts, its `/` is still the host's `/`.
We must replace it with the container's image filesystem. There are two
classic ways to do this.

### `chroot` — the old, leaky way

`chroot(2)` changes what `/` *resolves to* for a process. It is simple, but
it has a famous weakness: the old root is still mounted underneath, and a
process with enough privileges (`CAP_SYS_CHROOT`, which root has) can
**escape** it — there are well-known "chroot escape" tricks using an open
file descriptor or a second `chroot`. `chroot` hides the host root; it does
not *remove* it.

### `pivot_root` — what minidock uses

`pivot_root(2)` is stronger. Instead of just re-pointing `/`, it **swaps the
mount that backs `/`** for a new one and parks the old root at a directory you
choose. Once the old root is parked, you can **unmount and detach it**, so the
container literally has no mount entry that leads back to the host filesystem.
There is nothing left to escape *to*.

This is why minidock chooses `pivot_root`. The function lives in
[`internal/container/run_linux.go`](../internal/container/run_linux.go) as
`pivotInto(newroot)`.

### Walking through `pivotInto()` step by step

Here is the real code (lightly trimmed):

```go
func pivotInto(newroot string) error {
    // 1. Make all mounts private so our changes don't propagate to the host.
    syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, "")

    // 2. pivot_root requires newroot to be a mount point: bind-mount it to itself.
    syscall.Mount(newroot, newroot, "", syscall.MS_BIND|syscall.MS_REC, "")

    // 3. Make a place to park the old root.
    oldroot := filepath.Join(newroot, ".oldroot")
    os.MkdirAll(oldroot, 0o700)

    // 4. The switch: newroot becomes "/", old root appears under /.oldroot.
    syscall.PivotRoot(newroot, oldroot)

    // 5. Move into the new root, then detach and delete the old one.
    os.Chdir("/")
    syscall.Unmount("/.oldroot", syscall.MNT_DETACH)
    return os.Remove("/.oldroot")
}
```

Let's unpack each step.

**Step 1 — `mount("", "/", MS_REC | MS_PRIVATE)` (a.k.a. "make-rprivate").**
A *mount namespace* (we got one via `CLONE_NEWNS`, see
[mount namespaces](02-cgroups.md) and
[namespaces](01-namespaces.md)) starts as a *copy* of the host's mounts. But
copies can still be set to *propagate* events back to the host. We mark
everything under `/` as **private** and **recursive** (`MS_REC`) so that the
mounts we are about to make stay inside the container and never leak out to
the host. Skipping this is a real bug — your container mounts would show up on
the host.

**Step 2 — bind-mount `newroot` onto itself.** `pivot_root(2)` has a rule:
the new root *must be a mount point*, not just a plain directory. Our image
filesystem (the OverlayFS `merged` dir, see Part 2) is already a mount point,
but bind-mounting it to itself is a portable way to guarantee the rule holds.
A *bind mount* makes the same directory appear at a (here, identical) second
location.

**Step 3 — make `.oldroot`.** `pivot_root` needs a directory *inside the new
root* to stash the old root. We create `newroot/.oldroot`.

**Step 4 — `PivotRoot(newroot, .oldroot)`.** The actual swap. After this call:
`/` is the container's filesystem, and the host's old root is reachable at
`/.oldroot`.

**Step 5 — `chdir("/")`, then detach.** We move our working directory into the
new world, then `unmount("/.oldroot", MNT_DETACH)`. `MNT_DETACH` is a *lazy*
unmount: it detaches the mount immediately even if something is technically
still referencing it, and cleans up when the last reference drops. Finally we
`rmdir` the now-empty `.oldroot`. **At this point the host filesystem is gone
from the container's view entirely.** That is the security win over `chroot`.

```
BEFORE pivot_root                AFTER pivot_root + detach
-----------------                -------------------------
/  = host root                   /  = container image fs
|                                |
|-- .oldroot  (image fs,         (no path leads back to the
|              bind-mounted)      host root — it's detached)
```

### Why mount a fresh `/proc` afterwards

Right after the pivot, `Child()` does:

```go
syscall.Mount("proc", "/proc", "proc", 0, "")
```

`/proc` is a *virtual* filesystem the kernel generates on the fly. It shows
process info, and crucially it is **namespace-aware**: a `/proc` mounted from
*inside* our PID namespace shows *our* processes, where the workload is PID 1.

If we did not remount it, tools like `ps`, `top`, and `/proc/self` would
either be empty or (worse) reflect the host's PID namespace, breaking the
illusion — and `ps` would lie about what is running. Mounting a fresh `proc`
makes the inside look like a real, separate machine. (We can only do this
without disturbing the host because we are in our own mount namespace.)

---

## Part 2 — Union / overlay filesystems

Now the harder question: where does that root filesystem *come from*, and how
does every container get a private writable copy cheaply?

The answer is a **union filesystem** — specifically **OverlayFS**, a Linux
kernel feature that presents several directories *stacked on top of each
other* as a single merged directory. minidock's wrapper is in
[`internal/storage/rootfs_linux.go`](../internal/storage/rootfs_linux.go),
function `PrepareRootfs`.

### The four OverlayFS roles

OverlayFS has four kinds of directory:

| Role        | What it is                                              | Writable? |
|-------------|---------------------------------------------------------|-----------|
| `lowerdir`  | The read-only image layers (you can list several)       | No        |
| `upperdir`  | Where the container's writes land                       | Yes       |
| `workdir`   | Overlay's private bookkeeping scratch (must be empty)    | (kernel)  |
| `merged`    | The unified view — this is what the container sees as `/`| Yes       |

A read of a file checks the layers top-down and returns the first hit. A
*write* never touches the read-only layers; it goes to `upperdir`. That is the
whole trick.

### ASCII stack diagram

```
            ┌───────────────────────────────────┐
  merged →  │   what the container sees as  "/"  │   (the mount point)
            └───────────────────────────────────┘
                          ▲  union of:
                          │
   upperdir (RW)   ┌──────┴───────┐   ← container's writes go HERE
                   │  upper/      │     (e.g. /root/notes.txt you create)
                   └──────────────┘
                          ▲
   lowerdir (RO)   ┌──────┴───────┐   ← image layer N   (TOP, highest priority)
                   │  layer N     │
                   ├──────────────┤
                   │   ...        │   ← more image layers
                   ├──────────────┤
                   │  layer 0     │   ← base image layer (BOTTOM)
                   └──────────────┘
```

Reads resolve from the top down (upper first, then layer N, ... then layer 0).
Writes only ever modify `upper/`.

### Mapping the diagram to `PrepareRootfs`

```go
func PrepareRootfs(layerDirs []string, containerID string)
                                       (string, func() error, error) {
    base   := filepath.Join(paths.ContainerDir(containerID), "rootfs")
    upper  := filepath.Join(base, "upper")
    work   := filepath.Join(base, "work")
    merged := filepath.Join(base, "merged")
    // ... mkdir upper, work, merged ...

    // overlay expects lowerdir with the TOP layer first, so reverse our
    // bottom->top slice.
    lower := make([]string, len(layerDirs))
    for i, d := range layerDirs {
        lower[len(layerDirs)-1-i] = d
    }
    opts := "lowerdir=" + strings.Join(lower, ":") +
            ",upperdir=" + upper + ",workdir=" + work

    syscall.Mount("overlay", merged, "overlay", 0, opts)
    // ...
}
```

The per-container directories live under
`~/.minidock/containers/<id>/rootfs/` — that is `upper/`, `work/`, and
`merged/`. The cleanup function returned by `PrepareRootfs` unmounts `merged`
and removes only the `rootfs/` subdir when the container exits, leaving
`state.json` and `container.log` in place.

> **The layer-order gotcha.** Everywhere else in minidock layers are stored
> **bottom→top** (base first), because that is the natural order you build them
> in — see `Store.LayerDirs` in
> [`internal/image/store.go`](../internal/image/store.go). But the OverlayFS
> `lowerdir=` option wants them with the **TOP layer first** (highest priority
> first). That is exactly why `PrepareRootfs` reverses the slice before
> joining with `:`. Get this backwards and a file present in two layers would
> resolve to the wrong (older) version.

### Copy-up: how a write keeps the image pristine

Say `alpine:latest` ships `/etc/hostname` in a read-only lower layer, and
inside the container you do `echo demo > /etc/hostname`. OverlayFS performs a
**copy-up**: it copies the file from the lower layer *up into* `upperdir`
first, then applies your write there. The lower layer's original file is never
touched.

This is why the **image stays pristine** no matter what a container does, and
why you can run ten containers off one image: each gets its own tiny `upper/`,
and the big shared layers in `~/.minidock/layers/` are read-only and reused.

You can *see* this happen — Part 4 has a demonstration where you write a file
inside the container and then find it sitting in
`~/.minidock/containers/<id>/rootfs/upper/`.

---

## Part 3 — Whiteouts and opaque directories (deleting from a lower layer)

Copy-up explains *modifying* and *adding* files. But how does a higher layer
**delete** a file that exists in a lower, read-only layer? You cannot erase a
file you are not allowed to write to.

OverlayFS solves this with two markers:

- **Whiteout** — to hide a file that exists in a lower layer, the upper layer
  contains a *character device with major/minor 0/0* at that path. When
  overlay sees that whiteout, it pretends the file does not exist in the
  merged view.
- **Opaque directory** — to say "this whole directory replaces the lower one,
  ignore anything below," the directory carries the extended attribute
  `trusted.overlay.opaque="y"`.

### The `.wh.` convention in image tarballs

Inside an OCI/Docker **image layer tarball** these are encoded as plain files
so they survive being packed into a tar:

- A file named `.wh.<name>` means "delete `<name>` from the layers below."
- A file named `.wh..wh..opq` inside a directory means "this directory is
  opaque."

So if layer 2 wants to remove `/etc/motd` that layer 1 provided, layer 2's
tarball contains an entry `etc/.wh.motd`. When you extract that layer, you are
supposed to *translate* `.wh.motd` into either a kernel whiteout device or
delete-on-extract, depending on your storage driver.

### minidock does NOT handle these yet (Phase 4 TODO)

Look at `extractTar` in
[`internal/image/store.go`](../internal/image/store.go). Its `switch`
handles `TypeDir`, `TypeReg`, and `TypeSymlink`, and the `default` case
**silently skips** everything else:

```go
default:
    // hardlinks, char/block devices, fifos: skipped in this toy runtime.
```

That means:

- `.wh.` whiteout files are extracted as **ordinary files literally named
  `.wh.motd`** — they are *not* interpreted, so deletions in multi-layer
  images do not take effect.
- **Hardlinks** (`tar.TypeLink`) are skipped, so a file that was stored as a
  hardlink simply goes missing.
- **Device nodes** (char/block, `tar.TypeChar` / `tar.TypeBlock`) and FIFOs
  are skipped — fine for a toy, but a real rootfs has `/dev/null` etc.

For single-layer images like the Alpine minirootfs we import in Part 4, none
of this matters — there are no whiteouts and no hardlinks that break things.
It only bites you once you build or pull **multi-layer** images. Implementing
whiteout handling is listed as an exercise below and in the
[TODO](../TODO.md).

---

## Part 4 — The image model

minidock's image format is intentionally minimal. An **image** is:

> an **ordered list of layers** + a small **config** (default command and
> environment).

That is it. The type lives in
[`internal/image/image.go`](../internal/image/image.go):

```go
type Image struct {
    ID        string    // "sha256:" + layer hash
    Repo, Tag string    // e.g. "alpine", "latest"
    Layers    []string  // ordered bottom->top layer ids
    Cmd, Env  []string  // defaults if the user doesn't override
    CreatedAt time.Time
}
```

`Ref()` returns `"repo:tag"` (e.g. `alpine:latest`).

### Content addressing by SHA-256

Layers are **content-addressed**: a layer's id is a hash of its bytes, not a
name someone chose. In `Store.ImportRootfs` (in
[`internal/image/store.go`](../internal/image/store.go)) the id comes from
`hashFile`, which returns the **first 32 hex chars of the tarball's SHA-256**:

```go
return hex.EncodeToString(h.Sum(nil))[:32], nil
```

(A real runtime uses the full 64-char digest; 32 is plenty for a teaching
tool.) Content addressing gives you **automatic de-duplication**: importing
the same rootfs twice produces the same layer id, so the second import sees
the layer dir already exists and skips re-extracting:

```go
dir := s.LayerDir(layerID)
if _, err := os.Stat(dir); os.IsNotExist(err) {
    if err := extractTar(tarPath, dir); err != nil { ... }
}
```

### How `ImportRootfs` turns a tarball into a one-layer image

`import` is minidock's stand-in for `docker pull` — instead of speaking the
OCI registry protocol (a [TODO](../TODO.md)), it imports a local tar. The flow
in `ImportRootfs(tarPath, ref, cmd)`:

1. Hash the tarball → that is the single `layerID`.
2. If `~/.minidock/layers/<layerID>/` does not exist, `extractTar` unpacks the
   tar into it (already-extracted, as plain files on disk).
3. Build an `Image` with `Layers: []string{layerID}` and a default `Cmd`
   (falling back to `/bin/sh` if you did not pass one).
4. `put` it into the catalogue, replacing any existing image with the same
   `repo:tag`.

```
alpine-minirootfs.tar.gz
        │  sha256 → layerID (32 hex)
        ▼
~/.minidock/layers/<layerID>/   ← extracted files (etc/, bin/, ...)
        │
        ▼
index.json entry:  { Repo:"alpine", Tag:"latest",
                     Layers:["<layerID>"], Cmd:["/bin/sh"] }
```

### `index.json` is the manifest catalogue

There is one catalogue file: `~/.minidock/images/index.json`. It is a JSON
array of `Image` records — the list of every image you have, each pointing at
its ordered layer ids and its default cmd/env. `Store.load`/`save` read and
write the whole array; `Get` looks images up by `repo:tag` *or* by image-id
prefix; `List` powers `minidock images`.

Note that `Remove` (`minidock rmi`) only deletes the *catalogue entry* — it
leaves the layer dirs on disk, because **other images may share the same
layer**. Garbage-collecting orphaned layers is a deliberate
[TODO](../TODO.md).

### Security teaching moment: the "tar slip" defense

When you extract an untrusted tarball, a malicious entry can have a name like
`../../../../etc/passwd`. A naive extractor would happily write *outside* the
target directory and clobber host files. This is the classic **"tar slip" /
"Zip Slip"** vulnerability.

`extractTar` defends against it before writing each entry:

```go
target := filepath.Join(dst, hdr.Name)
if target != cleanDst &&
   !strings.HasPrefix(target, cleanDst+string(os.PathSeparator)) {
    return fmt.Errorf("unsafe path in tar: %q", hdr.Name)
}
```

`filepath.Join` cleans the path (collapsing `..`), and then we **verify the
result is still inside `dst`**. If it escaped, we refuse the whole import. The
lesson: *never trust paths from an archive* — always resolve them and confirm
they stay within your sandbox.

---

## Part 5 — Try it yourself

All of these run **inside WSL2** as root. First build the CLI (works on
Windows or in WSL2):

```bash
go build ./cmd/minidock      # produces bin/minidock(.exe)
```

### 1. Import Alpine and list images

```bash
# in WSL2, from the repo root
sudo ./bin/minidock import alpine-minirootfs-3.*.tar.gz alpine:latest
sudo ./bin/minidock images
```

`images` should now list `alpine:latest` with its short id.

### 2. Inspect the extracted layer on disk

The layer is stored **already extracted** — it is just a directory of files:

```bash
ls ~/.minidock/layers/                 # one dir, named with the 32-hex layer id
ls ~/.minidock/layers/*/               # bin/ etc/ usr/ ... a real rootfs
cat ~/.minidock/images/index.json      # the catalogue: repo/tag/layers/cmd
```

### 3. Watch copy-up populate a container's `upper/`

Run a container and create a file inside it:

```bash
sudo ./bin/minidock run --hostname demo --memory 64m --pids 50 \
     alpine:latest /bin/sh

# inside the container:
hostname                    # -> demo  (proves the UTS namespace)
ps -ef                      # -> our /bin/sh is PID 1 (fresh /proc)
echo "hello from inside" > /root/notes.txt
exit
```

While it was running (or, if scratch is cleaned on exit, run it in one
terminal and inspect from another), look at the per-container overlay
`upper/`:

```bash
# replace <id> with the container id (see: sudo ./bin/minidock ps)
sudo ls -R ~/.minidock/containers/<id>/rootfs/upper/
sudo cat   ~/.minidock/containers/<id>/rootfs/upper/root/notes.txt
```

Your `notes.txt` is in `upper/` — **not** in the shared, read-only image
layer. That is copy-up and the pristine-image property in action.

---

## Exercises

1. **Implement OverlayFS whiteouts in `extractTar`.** Detect tar entries whose
   base name starts with `.wh.`. For `.wh.<name>`, instead of writing a file,
   record that `<name>` should be deleted from lower layers — the simplest
   approach for minidock's extracted-on-disk layers is to translate it during
   the overlay mount, or to create a real whiteout (a `mknod` char device 0/0)
   in the layer. Handle `.wh..wh..opq` as an opaque-directory marker. Test with
   a two-layer build where the top layer deletes a file from the base.

2. **Handle hardlinks and device nodes.** Extend the `switch` in `extractTar`
   to handle `tar.TypeLink` (create a hardlink to the already-extracted target
   via `os.Link`) and, where running as root, `tar.TypeChar`/`tar.TypeBlock`
   (via a `mknod` syscall). Keep the tar-slip check for link targets too.

3. **Multi-layer image inspection.** Add a `minidock inspect <ref>` command (or
   extend `images`) that prints an image's ordered layer ids, the on-disk size
   of each layer dir, and the default `Cmd`/`Env`. This makes the layer model
   visible and sets you up to debug exercise 1.

4. **Layer garbage collection.** After `rmi`, scan `~/.minidock/layers/` for
   layer ids no longer referenced by any image in `index.json` and offer to
   delete them. (Mind shared layers!)

---

## Further reading

- `pivot_root(2)` — the syscall behind `pivotInto`, and its mount-point rules.
- `mount(2)` — `MS_BIND`, `MS_REC`, `MS_PRIVATE`, and the propagation flags.
- `mount_namespaces(7)` — how mount namespaces and propagation interact.
- Linux kernel docs: **Documentation/filesystems/overlayfs.rst** —
  `lowerdir`/`upperdir`/`workdir`, copy-up, whiteouts, and opaque dirs.
- **OCI Image Format Specification** (image-spec) — the real-world layer +
  config + manifest model that minidock's `index.json` is a miniature of.

---

Next: see [namespaces](01-namespaces.md) and
[cgroups and resources](02-cgroups.md) for the isolation and
limits that wrap this filesystem, or the [architecture](../ARCHITECTURE.md)
overview for how the pieces fit together.
