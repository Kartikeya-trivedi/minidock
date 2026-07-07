// Package api defines the wire protocol between the minidock CLI (client) and
// minidockd (daemon): the JSON request/response types and a small HTTP client.
//
// These types are deliberately self-contained (they don't import spec/state) so
// the protocol is a stable contract independent of internal representations —
// the same separation Docker keeps between its Engine API and its internals.
package api

// DefaultTCP is where the daemon listens on non-Linux hosts (Linux uses a unix
// socket; see internal/paths.Sock).
const DefaultTCP = "127.0.0.1:2475"

// APIVersion is the protocol version reported by /version.
const APIVersion = "1.0"

// VersionResponse is returned by GET /version.
type VersionResponse struct {
	Server     string `json:"server"`
	APIVersion string `json:"api_version"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Go         string `json:"go"`
}

// ResourcesSpec mirrors the cgroup limits for a container on the wire.
type ResourcesSpec struct {
	MemoryBytes int64  `json:"memory_bytes"`
	CPUMax      string `json:"cpu_max"`
	PidsMax     int64  `json:"pids_max"`
}

// ContainerCreateRequest is the body of POST /containers/create.
type ContainerCreateRequest struct {
	Image     string        `json:"image"`
	Cmd       []string      `json:"cmd"`
	Name      string        `json:"name"`
	Hostname  string        `json:"hostname"`
	Env       []string      `json:"env"`
	Resources ResourcesSpec `json:"resources"`
}

// IDResponse carries a single id (e.g. from create).
type IDResponse struct {
	ID string `json:"id"`
}

// ContainerSummary is one row of GET /containers/json.
type ContainerSummary struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Image    string `json:"image"`
	Command  string `json:"command"`
	Pid      int    `json:"pid"`
	Status   string `json:"status"`
	ExitCode int    `json:"exit_code"`
	Created  string `json:"created"`
}

// ContainerInspect is the detailed view from GET /containers/{id}/json.
type ContainerInspect struct {
	ContainerSummary
	Hostname  string        `json:"hostname"`
	Env       []string      `json:"env"`
	Resources ResourcesSpec `json:"resources"`
}

// StopRequest is the body of POST /containers/{id}/stop.
type StopRequest struct {
	TimeoutSeconds int `json:"timeout_seconds"`
}

// KillRequest is the body of POST /containers/{id}/kill.
type KillRequest struct {
	Signal string `json:"signal"`
}

// ExecRequest is the body of POST /containers/{id}/exec.
type ExecRequest struct {
	Cmd []string `json:"cmd"`
}

// ImageSummary is one row of GET /images/json (also returned by import).
type ImageSummary struct {
	ID      string `json:"id"`
	Repo    string `json:"repo"`
	Tag     string `json:"tag"`
	Layers  int    `json:"layers"`
	Created string `json:"created"`
}

// ImageImportRequest is the body of POST /images/import. TarPath is a path on
// the DAEMON's filesystem (client and daemon share a machine here).
type ImageImportRequest struct {
	TarPath string   `json:"tar_path"`
	Ref     string   `json:"ref"`
	Cmd     []string `json:"cmd"`
}

// ImageBuildRequest is the body of POST /images/build (paths are daemon-side).
type ImageBuildRequest struct {
	Minifile string `json:"minifile"`
	Context  string `json:"context"`
	Tag      string `json:"tag"`
}

// BuildResponse is returned by POST /images/build.
type BuildResponse struct {
	ID    string   `json:"id"`
	Ref   string   `json:"ref"`
	Steps []string `json:"steps"`
}

// ImageRemoveRequest is the body of POST /images/remove.
type ImageRemoveRequest struct {
	Ref string `json:"ref"`
}

// ErrorResponse is the body returned for any non-2xx status.
type ErrorResponse struct {
	Message string `json:"message"`
}
