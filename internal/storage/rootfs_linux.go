//go:build linux

// Package storage turns a stack of image layers into a single writable root
// filesystem using OverlayFS. Each container's scratch space lives under its own
// directory: ~/.minidock/containers/<id>/rootfs/.
package storage

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"minidock/internal/paths"
)

// PrepareRootfs stacks layerDirs (ordered bottom->top) into one merged root
// filesystem and returns its path plus a cleanup function that unmounts and
// removes only the rootfs scratch (leaving state.json and logs intact).
func PrepareRootfs(layerDirs []string, containerID string) (string, func() error, error) {
	base := filepath.Join(paths.ContainerDir(containerID), "rootfs")
	upper := filepath.Join(base, "upper")
	work := filepath.Join(base, "work")
	merged := filepath.Join(base, "merged")
	for _, d := range []string{upper, work, merged} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", nil, err
		}
	}

	// overlay wants lowerdir with the TOP layer first, so reverse bottom->top.
	lower := make([]string, len(layerDirs))
	for i, d := range layerDirs {
		lower[len(layerDirs)-1-i] = d
	}
	opts := "lowerdir=" + strings.Join(lower, ":") + ",upperdir=" + upper + ",workdir=" + work

	if err := syscall.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		return "", nil, err
	}
	cleanup := func() error {
		_ = syscall.Unmount(merged, 0)
		return os.RemoveAll(base)
	}
	return merged, cleanup, nil
}
