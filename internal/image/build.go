package image

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BuildResult reports what a build did so the CLI can print a transcript.
type BuildResult struct {
	Image *Image
	Steps []string
}

// Build reads a Minifile and produces a new image. The Minifile format is a
// deliberately tiny subset of Dockerfile:
//
//	FROM <ref>           start from an existing image (inherit its layers/config)
//	COPY <src> <dst>     copy files from the build context into a new top layer
//	ENV  KEY=VALUE       add a default environment variable
//	CMD  <cmd...>        set the default command
//	RUN  <cmd...>        *** NOT IMPLEMENTED — this is one of your TODOs ***
//
// contextDir is the directory that COPY reads source files from.
func (s *Store) Build(minifilePath, contextDir, ref string) (*BuildResult, error) {
	f, err := os.Open(minifilePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	repo, tag := splitRef(ref)
	res := &BuildResult{}

	var base *Image
	var layers []string
	var cmd, env []string

	// COPY writes into a single fresh "build layer" stacked on top of FROM.
	newLayerID := fmt.Sprintf("build-%s-%s", strings.ReplaceAll(repo, "/", "_"), tag)
	newLayerDir := s.LayerDir(newLayerID)
	if err := os.RemoveAll(newLayerDir); err != nil { // start clean on rebuild
		return nil, err
	}
	if err := os.MkdirAll(newLayerDir, 0o755); err != nil {
		return nil, err
	}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		instr, args, _ := strings.Cut(line, " ")
		args = strings.TrimSpace(args)

		switch strings.ToUpper(instr) {
		case "FROM":
			base, err = s.Get(args)
			if err != nil {
				return nil, fmt.Errorf("FROM: %w", err)
			}
			layers = append(layers, base.Layers...)
			cmd = base.Cmd
			env = append(env, base.Env...)
			res.Steps = append(res.Steps, "FROM "+args)

		case "COPY":
			if base == nil {
				return nil, fmt.Errorf("COPY before FROM")
			}
			fields := strings.Fields(args)
			if len(fields) != 2 {
				return nil, fmt.Errorf("COPY needs exactly <src> <dst>")
			}
			src := filepath.Join(contextDir, fields[0])
			dst := filepath.Join(newLayerDir, strings.TrimPrefix(fields[1], "/"))
			if err := copyPath(src, dst); err != nil {
				return nil, fmt.Errorf("COPY: %w", err)
			}
			res.Steps = append(res.Steps, "COPY "+args)

		case "ENV":
			env = append(env, args)
			res.Steps = append(res.Steps, "ENV "+args)

		case "CMD":
			cmd = strings.Fields(args)
			res.Steps = append(res.Steps, "CMD "+args)

		case "RUN":
			// TODO(you): implement RUN. It is the hardest instruction because it
			// must execute <args> *inside* a throwaway container whose rootfs is
			// the layers built so far, then snapshot the filesystem changes as a
			// new layer. The full design is in docs/06-build-and-registry.md.
			return nil, fmt.Errorf("RUN is not implemented yet — see docs/06-build-and-registry.md and TODO.md (Phase 6)")

		default:
			return nil, fmt.Errorf("unknown instruction %q", instr)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if base == nil {
		return nil, fmt.Errorf("Minifile must start with a FROM instruction")
	}

	layers = append(layers, newLayerID)
	img := Image{
		ID:        "sha256:" + newLayerID,
		Repo:      repo,
		Tag:       tag,
		Layers:    layers,
		Cmd:       cmd,
		Env:       env,
		CreatedAt: time.Now(),
	}
	if err := s.put(img); err != nil {
		return nil, err
	}
	res.Image = &img
	return res, nil
}

// copyPath copies a file or directory tree from src to dst.
func copyPath(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(dst, info.Mode()); err != nil {
			return err
		}
		for _, e := range entries {
			if err := copyPath(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, info.Mode())
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
