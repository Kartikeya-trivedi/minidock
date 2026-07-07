//go:build !linux

package container

import (
	"fmt"
	"io"
	"os"
	"runtime"

	"minidock/internal/spec"
)

// Compile-only stubs for non-Linux hosts. The daemon, API, image store, and CLI
// all build and run here; only the act of starting/entering a container needs
// Linux kernel features, so these return a clear "use WSL2" error.

type Process struct{}

func Spawn(s spec.Spec, stdout, stderr io.Writer) (*Process, error) {
	return nil, fmt.Errorf("running containers needs Linux kernel features (you are on %s); use WSL2 or a Linux VM", runtime.GOOS)
}

func (p *Process) Pid() int                   { return 0 }
func (p *Process) Wait() int                  { return 1 }
func (p *Process) Signal(sig os.Signal) error { return fmt.Errorf("containers are Linux-only") }

func Exec(pid int, cmd []string, stdout, stderr io.Writer) (int, error) {
	return 1, fmt.Errorf("exec needs Linux; use WSL2")
}

func Child() { panic("container child invoked on a non-Linux host") }
