//go:build !linux

// Stubs so the project compiles on non-Linux hosts (e.g. building the CLI on
// Windows). cgroups are a Linux kernel feature and have no equivalent here, so
// the engine refuses to actually run a container off Linux anyway.
package cgroups

import (
	"errors"

	"minidock/internal/spec"
)

type Cgroup struct{}

func New(id string, r spec.Resources) (*Cgroup, error) {
	return nil, errors.New("cgroups are a Linux-only feature")
}

func (c *Cgroup) AddPid(pid int) error { return nil }
func (c *Cgroup) Remove() error        { return nil }
func (c *Cgroup) Path() string         { return "" }
