//go:build !linux

package api

import "net/http"

// Off Linux there are no unix sockets in the standard toolchain story, so the
// daemon and client use a local TCP port instead.
func transport() (*http.Transport, string) {
	return &http.Transport{}, "http://" + DefaultTCP
}

func endpointLabel() string { return "tcp://" + DefaultTCP }
