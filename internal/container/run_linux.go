//go:build linux

package container

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"minidock/internal/cgroups"
	"minidock/internal/network"
	"minidock/internal/spec"
)

// Process is a started, supervised container. Spawn returns one as soon as the
// container's init process is running; the caller (the daemon) keeps it to Wait
// for exit or to deliver signals.
type Process struct {
	cmd *exec.Cmd
	cg  *cgroups.Cgroup
}

// Spawn creates a container from s and starts it WITHOUT blocking — the detached,
// daemon-friendly counterpart to a blocking "run". stdout/stderr receive the
// container's output (the daemon points them at a log file).
//
// The mechanics are the same as a foreground runtime: cgroup first, then a
// child launched into fresh namespaces via /proc/self/exe __child, released
// through a sync pipe once it has been placed in the cgroup.
func Spawn(s spec.Spec, stdout, stderr io.Writer) (*Process, error) {
	cg, err := cgroups.New(s.ID, s.Resources)
	if err != nil {
		return nil, err
	}

	syncR, syncW, err := os.Pipe()
	if err != nil {
		_ = cg.Remove()
		return nil, err
	}

	cmd := exec.Command("/proc/self/exe", "__child")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.ExtraFiles = []*os.File{syncR} // -> fd 3 in the child
	specJSON, _ := json.Marshal(s)
	cmd.Env = append(os.Environ(), "MINIDOCK_SPEC="+string(specJSON))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS |
			syscall.CLONE_NEWIPC | syscall.CLONE_NEWNET,
		Unshareflags: syscall.CLONE_NEWNS,
		// Start a new session so the container is fully detached from the
		// daemon's controlling terminal and process group.
		Setsid: true,
	}

	if err := cmd.Start(); err != nil {
		syncR.Close()
		syncW.Close()
		_ = cg.Remove()
		return nil, fmt.Errorf("start container: %w", err)
	}
	syncR.Close() // child holds its own copy now

	p := &Process{cmd: cmd, cg: cg}
	if err := cg.AddPid(cmd.Process.Pid); err != nil {
		fmt.Fprintln(os.Stderr, "minidockd: warning: could not apply cgroup limits:", err)
	}
	syncW.Close() // release the child
	return p, nil
}

// Pid returns the host PID of the container's init process (PID 1 inside).
func (p *Process) Pid() int { return p.cmd.Process.Pid }

// Wait blocks until the container exits, removes its cgroup, and returns the
// exit code.
func (p *Process) Wait() int {
	err := p.cmd.Wait()
	_ = p.cg.Remove()
	return exitCode(err)
}

// Signal delivers a signal to the container's init process. Because PID 1 owns
// the PID namespace, signalling it (e.g. SIGTERM then SIGKILL) brings down the
// whole container.
func (p *Process) Signal(sig os.Signal) error { return p.cmd.Process.Signal(sig) }

// Child runs INSIDE the new namespaces; it is invoked as `minidockd __child`.
// The kernel has already placed us in fresh namespaces (via Cloneflags); we make
// the inside look like a real machine and then become the user's process.
func Child() {
	var s spec.Spec
	if err := json.Unmarshal([]byte(os.Getenv("MINIDOCK_SPEC")), &s); err != nil {
		fail("decode spec", err)
	}

	// Wait for the daemon to finish cgroup placement (EOF on fd 3).
	if sync := os.NewFile(3, "sync"); sync != nil {
		_, _ = io.Copy(io.Discard, sync)
		_ = sync.Close()
	}

	if err := syscall.Sethostname([]byte(s.Hostname)); err != nil {
		fail("sethostname", err)
	}
	_ = network.SetupLoopback()
	if err := pivotInto(s.RootfsPath); err != nil {
		fail("set up rootfs", err)
	}
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		fail("mount /proc", err)
	}

	path, err := exec.LookPath(s.Cmd[0])
	if err != nil {
		path = s.Cmd[0]
	}
	env := s.Env
	if len(env) == 0 {
		env = []string{
			"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
			"HOME=/root", "TERM=xterm",
		}
	}
	if err := syscall.Exec(path, s.Cmd, env); err != nil {
		fail("exec "+s.Cmd[0], err)
	}
}

// pivotInto makes newroot the process's "/" using pivot_root(2).
func pivotInto(newroot string) error {
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make-rprivate: %w", err)
	}
	if err := syscall.Mount(newroot, newroot, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind newroot: %w", err)
	}
	oldroot := filepath.Join(newroot, ".oldroot")
	if err := os.MkdirAll(oldroot, 0o700); err != nil {
		return err
	}
	if err := syscall.PivotRoot(newroot, oldroot); err != nil {
		return fmt.Errorf("pivot_root: %w", err)
	}
	if err := os.Chdir("/"); err != nil {
		return err
	}
	if err := syscall.Unmount("/.oldroot", syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount oldroot: %w", err)
	}
	return os.Remove("/.oldroot")
}

func fail(what string, err error) {
	fmt.Fprintf(os.Stderr, "container init: %s: %v\n", what, err)
	os.Exit(127)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	return 1
}
