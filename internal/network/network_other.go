//go:build !linux

package network

// No network namespaces off Linux; nothing to do.
func SetupLoopback() error { return nil }
