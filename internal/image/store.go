package image

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"minidock/internal/paths"
)

// Store is the local image database. It keeps a catalogue (index.json) and the
// extracted layer directories.
type Store struct {
	imagesDir string
	layersDir string
}

// Open prepares directories and returns a Store.
func Open() (*Store, error) {
	if err := paths.EnsureAll(); err != nil {
		return nil, err
	}
	return &Store{imagesDir: paths.Images(), layersDir: paths.Layers()}, nil
}

const indexName = "index.json"

func (s *Store) indexPath() string { return filepath.Join(s.imagesDir, indexName) }

// load reads the whole catalogue (nil if it does not exist yet).
func (s *Store) load() ([]Image, error) {
	b, err := os.ReadFile(s.indexPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var imgs []Image
	if err := json.Unmarshal(b, &imgs); err != nil {
		return nil, err
	}
	return imgs, nil
}

func (s *Store) save(imgs []Image) error {
	b, _ := json.MarshalIndent(imgs, "", "  ")
	return os.WriteFile(s.indexPath(), b, 0o644)
}

// List returns every image in the catalogue.
func (s *Store) List() ([]Image, error) { return s.load() }

// splitRef parses "repo:tag", defaulting the tag to "latest".
func splitRef(ref string) (repo, tag string) {
	if i := strings.LastIndex(ref, ":"); i >= 0 {
		return ref[:i], ref[i+1:]
	}
	return ref, "latest"
}

// Get finds an image by "repo:tag" or by image-id prefix.
func (s *Store) Get(ref string) (*Image, error) {
	repo, tag := splitRef(ref)
	imgs, err := s.load()
	if err != nil {
		return nil, err
	}
	for i := range imgs {
		if imgs[i].Repo == repo && imgs[i].Tag == tag {
			return &imgs[i], nil
		}
		if strings.HasPrefix(strings.TrimPrefix(imgs[i].ID, "sha256:"), strings.TrimPrefix(ref, "sha256:")) {
			return &imgs[i], nil
		}
	}
	return nil, fmt.Errorf("image %q not found (run `minidock images` to list, or `minidock import` to add one)", ref)
}

// put inserts an image, replacing any existing image with the same repo:tag.
func (s *Store) put(img Image) error {
	imgs, _ := s.load()
	out := imgs[:0]
	for _, e := range imgs {
		if e.Repo == img.Repo && e.Tag == img.Tag {
			continue
		}
		out = append(out, e)
	}
	out = append(out, img)
	return s.save(out)
}

// Remove deletes an image from the catalogue (layers are left on disk because
// other images may share them — garbage-collecting layers is a TODO).
func (s *Store) Remove(ref string) error {
	repo, tag := splitRef(ref)
	imgs, err := s.load()
	if err != nil {
		return err
	}
	kept := imgs[:0]
	found := false
	for _, e := range imgs {
		if e.Repo == repo && e.Tag == tag {
			found = true
			continue
		}
		kept = append(kept, e)
	}
	if !found {
		return fmt.Errorf("image %q not found", ref)
	}
	return s.save(kept)
}

// LayerDir returns the directory holding a layer's extracted files.
func (s *Store) LayerDir(id string) string { return filepath.Join(s.layersDir, id) }

// LayerDirs resolves an image's layer ids to absolute directories (bottom->top).
func (s *Store) LayerDirs(img *Image) []string {
	dirs := make([]string, len(img.Layers))
	for i, id := range img.Layers {
		dirs[i] = s.LayerDir(id)
	}
	return dirs
}

// ImportRootfs creates a new single-layer image from a root filesystem tarball
// (for example alpine-minirootfs-*.tar.gz). This is minidock's stand-in for
// `docker pull`: rather than talk to a registry we import a local tar.
func (s *Store) ImportRootfs(tarPath, ref string, cmd []string) (*Image, error) {
	repo, tag := splitRef(ref)

	// Content-addressing: the layer id is the hash of the tarball, so importing
	// the same rootfs twice reuses the already-extracted files.
	layerID, err := hashFile(tarPath)
	if err != nil {
		return nil, err
	}
	dir := s.LayerDir(layerID)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := extractTar(tarPath, dir); err != nil {
			return nil, fmt.Errorf("extract layer: %w", err)
		}
	}

	if len(cmd) == 0 {
		cmd = []string{"/bin/sh"}
	}
	img := Image{
		ID:        "sha256:" + layerID,
		Repo:      repo,
		Tag:       tag,
		Layers:    []string{layerID},
		Cmd:       cmd,
		CreatedAt: time.Now(),
	}
	if err := s.put(img); err != nil {
		return nil, err
	}
	return &img, nil
}

// hashFile returns the first 32 hex chars of a file's SHA-256. (A real runtime
// uses the full 64-char digest; 32 is plenty to avoid collisions in a toy.)
func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

// extractTar unpacks a .tar or .tar.gz into dst. It is written from scratch (no
// third-party deps) so you can see exactly how an image layer becomes files on
// disk.
//
// NOTE: This handles the common cases (dirs, regular files, symlinks). A
// production runtime must also handle hardlinks, device nodes, xattrs, and
// OverlayFS whiteouts (".wh." files that delete a path from a lower layer).
// Those are good exercises — see docs/03-filesystem-and-images.md.
func extractTar(src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()

	var r io.Reader = f
	if strings.HasSuffix(src, ".gz") || strings.HasSuffix(src, ".tgz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}

	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	cleanDst := filepath.Clean(dst)

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		// Security: reject entries that would escape dst via "../" (a classic
		// "tar slip" / "Zip Slip" vulnerability).
		target := filepath.Join(dst, hdr.Name)
		if target != cleanDst && !strings.HasPrefix(target, cleanDst+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe path in tar: %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			out.Close()
		case tar.TypeSymlink:
			_ = os.Remove(target)
			// Symlink creation can fail on some filesystems (notably when
			// extracting a Linux rootfs on Windows). Don't abort the whole
			// import for that — just skip the link.
			_ = os.Symlink(hdr.Linkname, target)
		default:
			// hardlinks, char/block devices, fifos: skipped in this toy runtime.
		}
	}
	return nil
}
