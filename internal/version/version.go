// Package version holds the single source of truth for the minidock version,
// shared by the client (internal/cli) and the daemon (internal/daemon).
package version

// Version is the minidock release. The "-engine" suffix marks the move from a
// one-shot CLI to a client/daemon engine.
const Version = "0.2.0-engine"
