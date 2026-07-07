// Package container is minidock's engine: it turns an image + config into a
// running, isolated process and exposes primitives to supervise it.
//
// The platform-specific work is in run_linux.go (real namespaces, cgroups,
// OverlayFS pivot) and run_other.go (compile-only stubs). The daemon
// (internal/daemon) drives this package; the CLI no longer calls it directly —
// it talks to the daemon over the API instead.
//
// Key types/functions (Linux):
//
//	Spawn(spec, stdout, stderr) (*Process, error)  start a container, non-blocking
//	(*Process).Pid() / Wait() / Signal()           supervise it
//	Exec(pid, cmd, stdout, stderr)                  run a command inside a container
//	Child()                                         the inside-the-namespaces init
package container
