//go:build linux

package daemon

import (
	"net"
	"os"

	"minidock/internal/paths"
)

// listen creates the daemon's unix domain socket (like dockerd's docker.sock),
// removing any stale socket left by a previous run.
func listen() (net.Listener, error) {
	if err := paths.EnsureAll(); err != nil {
		return nil, err
	}
	sock := paths.Sock()
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(sock, 0o660)
	return ln, nil
}

func listenLabel() string { return "unix://" + paths.Sock() }
