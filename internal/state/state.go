// Package state persists container records to disk. Each container gets its own
// directory under ~/.minidock/containers/<id>/ with a state.json inside; this
// is what powers `minidock ps`, `inspect`, and `rm`, and lets the daemon
// rediscover containers after a restart.
package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"minidock/internal/paths"
	"minidock/internal/spec"
)

// Status is the lifecycle state of a container.
type Status string

const (
	StatusCreated Status = "created"
	StatusRunning Status = "running"
	StatusStopped Status = "stopped"
)

// Container is the on-disk record of a single container. It stores enough
// configuration (image, cmd, hostname, env, resources) for the daemon to
// (re)start it, plus the live runtime fields (pid, status, exit code).
type Container struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Image     string         `json:"image"`
	Cmd       []string       `json:"cmd"`
	Hostname  string         `json:"hostname"`
	Env       []string       `json:"env"`
	Resources spec.Resources `json:"resources"`
	Pid       int            `json:"pid"`
	Status    Status         `json:"status"`
	ExitCode  int            `json:"exit_code"`
	CreatedAt time.Time      `json:"created_at"`
}

// Store reads and writes Container records.
type Store struct{}

// Open ensures the storage directories exist and returns a Store.
func Open() (*Store, error) {
	if err := paths.EnsureAll(); err != nil {
		return nil, err
	}
	return &Store{}, nil
}

func (s *Store) path(id string) string {
	return filepath.Join(paths.ContainerDir(id), "state.json")
}

// Save writes (or overwrites) a container record, creating its directory.
func (s *Store) Save(c *Container) error {
	if err := os.MkdirAll(paths.ContainerDir(c.ID), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path(c.ID), b, 0o644)
}

// Load reads one container record by full id.
func (s *Store) Load(id string) (*Container, error) {
	b, err := os.ReadFile(s.path(id))
	if err != nil {
		return nil, err
	}
	var c Container
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// Remove deletes the entire per-container directory (state, logs, scratch).
func (s *Store) Remove(id string) error { return os.RemoveAll(paths.ContainerDir(id)) }

// List returns all container records, newest first.
func (s *Store) List() ([]*Container, error) {
	entries, err := os.ReadDir(paths.Containers())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Container
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if c, err := s.Load(e.Name()); err == nil {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}
