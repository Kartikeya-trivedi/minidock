// Package spec defines the data structures that describe a container *before*
// it runs. It is a "leaf" package: it imports nothing of our own, so every other
// package can import it without creating import cycles.
package spec

// Resources describes cgroup v2 limits applied to a container.
// A zero value for a field means "no limit for that dimension".
type Resources struct {
	MemoryBytes int64  // -> memory.max   (hard memory cap, in bytes)
	CPUMax      string // -> cpu.max      ("<quota> <period>", e.g. "50000 100000" = 50% of one CPU)
	PidsMax     int64  // -> pids.max     (maximum number of processes)
}

// Spec is the complete description of a container to create. The CLI builds it,
// and the engine serializes it (as JSON, via the MINIDOCK_SPEC env var) into the
// child process that runs inside the new namespaces.
type Spec struct {
	ID         string    `json:"id"`          // random 32-hex unique id
	Name       string    `json:"name"`        // optional human name
	Image      string    `json:"image"`       // image reference, e.g. "alpine:latest"
	Cmd        []string  `json:"cmd"`         // command + args to run as PID 1
	Env        []string  `json:"env"`         // environment ("KEY=VALUE")
	Hostname   string    `json:"hostname"`    // hostname inside the UTS namespace
	RootfsPath string    `json:"rootfs_path"` // merged OverlayFS dir the child pivots into
	Resources  Resources `json:"resources"`   // cgroup limits
}
