//go:build linux

package api

import (
	"context"
	"net"
	"net/http"

	"minidock/internal/paths"
)

// On Linux the daemon listens on a unix domain socket (like dockerd's
// /var/run/docker.sock). We dial that socket but still speak HTTP over it, so
// the base URL host ("unix") is just a placeholder the DialContext ignores.
func transport() (*http.Transport, string) {
	sock := paths.Sock()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}
	return tr, "http://unix"
}

func endpointLabel() string { return "unix://" + paths.Sock() }
