// Package paths centralizes where minidock keeps its data on disk.
//
// Everything lives under ~/.minidock (override with MINIDOCK_HOME):
//
//	~/.minidock/
//	  images/index.json        the image catalogue (repo:tag -> layers)
//	  layers/<id>/             extracted files of each image layer
//	  containers/<id>/         one directory per container, holding:
//	      state.json             the persisted record
//	      container.log          captured stdout+stderr
//	      rootfs/{upper,work,merged}   the OverlayFS scratch space
//	  minidock.sock            the daemon's unix socket (Linux)
package paths

import (
	"os"
	"path/filepath"
)

// Base returns the root directory for all minidock data.
func Base() string {
	if v := os.Getenv("MINIDOCK_HOME"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".minidock")
}

func Images() string     { return filepath.Join(Base(), "images") }
func Layers() string     { return filepath.Join(Base(), "layers") }
func Containers() string { return filepath.Join(Base(), "containers") }

// ContainerDir is the per-container directory (state, logs, rootfs scratch).
func ContainerDir(id string) string { return filepath.Join(Containers(), id) }

// ContainerLog is where a container's captured output is written.
func ContainerLog(id string) string { return filepath.Join(ContainerDir(id), "container.log") }

// Sock is the unix socket the daemon listens on (Linux). On other platforms the
// daemon falls back to TCP; see internal/daemon and internal/api.
func Sock() string { return filepath.Join(Base(), "minidock.sock") }

// EnsureAll creates the top-level storage directories if missing.
func EnsureAll() error {
	for _, d := range []string{Base(), Images(), Layers(), Containers()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}
