//go:build linux

package container

import (
	"fmt"
	"io"
	"os/exec"
	"strconv"
)

// Exec runs cmd inside the namespaces of an already-running container (identified
// by its host PID) and streams output to stdout/stderr. It returns the command's
// exit code.
//
// We shell out to `nsenter` (from util-linux) for readability — it opens
// /proc/<pid>/ns/* and calls setns(2) for each namespace, then execs the command.
// Reimplementing that directly with the setns(2) syscall in Go is a great
// exercise and is tracked as a TODO (Phase: exec).
func Exec(pid int, cmd []string, stdout, stderr io.Writer) (int, error) {
	if _, err := exec.LookPath("nsenter"); err != nil {
		return 1, fmt.Errorf("exec requires the 'nsenter' tool (util-linux), which was not found in PATH")
	}
	args := []string{"-t", strconv.Itoa(pid), "-m", "-u", "-i", "-n", "-p", "--"}
	args = append(args, cmd...)
	c := exec.Command("nsenter", args...)
	c.Stdout, c.Stderr = stdout, stderr
	err := c.Run()
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return 1, err
}
