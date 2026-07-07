//go:build !linux

package daemon

import (
	"net"

	"minidock/internal/api"
)

// Off Linux the daemon listens on a local TCP port instead of a unix socket.
func listen() (net.Listener, error) { return net.Listen("tcp", api.DefaultTCP) }

func listenLabel() string { return "tcp://" + api.DefaultTCP }
