//go:build !linux

package storage

import "errors"

// OverlayFS is Linux-only. The daemon still builds on other platforms; it just
// can't actually start containers there.
func PrepareRootfs(layerDirs []string, containerID string) (string, func() error, error) {
	return "", nil, errors.New("OverlayFS root filesystems are Linux-only")
}
