//go:build linux

// Package cgroups applies resource limits using cgroups v2 (the "unified
// hierarchy" mounted at /sys/fs/cgroup). A cgroup is a directory; you create
// limits by writing numbers into files inside it, and you add a process by
// writing its PID into cgroup.procs.
//
// Confirm your system uses v2:  stat -fc %T /sys/fs/cgroup   # should print "cgroup2fs"
// (WSL2 and all modern distros default to v2.)
package cgroups

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"minidock/internal/spec"
)

const root = "/sys/fs/cgroup"

// Cgroup is one created cgroup directory under /sys/fs/cgroup/minidock/<id>.
type Cgroup struct{ path string }

// New creates a cgroup named after the container id and applies the limits.
func New(id string, r spec.Resources) (*Cgroup, error) {
	// To use a controller (cpu/memory/pids) in a child cgroup, the parent must
	// "delegate" it by listing it in cgroup.subtree_control. Enable them at the
	// root and at our own minidock/ group. Best-effort: it may already be set,
	// or be refused if minidock isn't running as the cgroup's owner.
	_ = os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte("+cpu +memory +pids"), 0o644)
	parent := filepath.Join(root, "minidock")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, fmt.Errorf("create cgroup parent: %w (run as root? is cgroup v2 mounted?)", err)
	}
	_ = os.WriteFile(filepath.Join(parent, "cgroup.subtree_control"), []byte("+cpu +memory +pids"), 0o644)

	path := filepath.Join(parent, id)
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, fmt.Errorf("create cgroup: %w", err)
	}
	c := &Cgroup{path: path}

	if r.MemoryBytes > 0 {
		if err := c.write("memory.max", strconv.FormatInt(r.MemoryBytes, 10)); err != nil {
			return nil, err
		}
	}
	if r.PidsMax > 0 {
		if err := c.write("pids.max", strconv.FormatInt(r.PidsMax, 10)); err != nil {
			return nil, err
		}
	}
	if r.CPUMax != "" {
		if err := c.write("cpu.max", r.CPUMax); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Path returns the cgroup directory.
func (c *Cgroup) Path() string { return c.path }

func (c *Cgroup) write(file, value string) error {
	if err := os.WriteFile(filepath.Join(c.path, file), []byte(value), 0o644); err != nil {
		return fmt.Errorf("cgroup write %s=%s: %w", file, value, err)
	}
	return nil
}

// AddPid moves a process (and its future children) into this cgroup.
func (c *Cgroup) AddPid(pid int) error { return c.write("cgroup.procs", strconv.Itoa(pid)) }

// Remove deletes the cgroup. It only succeeds once every process inside has
// exited, so call it after the container has been waited on.
func (c *Cgroup) Remove() error { return os.Remove(c.path) }
