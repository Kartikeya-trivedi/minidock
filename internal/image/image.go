// Package image models container images and stores them locally.
//
// A real OCI image is: a set of filesystem layers (tarballs) + a JSON config
// (default command, env, etc.) + a manifest tying them together, all addressed
// by the SHA-256 of their content. We keep the same *shape* but simplified:
// layers are stored already-extracted as plain directories, and a single
// index.json plays the role of the manifest catalogue.
package image

import "time"

// Image is one named image (repo:tag) made of an ordered list of layers.
// Layers are listed bottom-first: Layers[0] is the base, the last is the top.
type Image struct {
	ID        string    `json:"id"`     // "sha256:<hex>" derived from content
	Repo      string    `json:"repo"`   // e.g. "alpine"
	Tag       string    `json:"tag"`    // e.g. "latest"
	Layers    []string  `json:"layers"` // ordered layer ids (bottom -> top)
	Cmd       []string  `json:"cmd"`    // default command if `run` gives none
	Env       []string  `json:"env"`    // default environment ("KEY=VALUE")
	CreatedAt time.Time `json:"created_at"`
}

// Ref returns the "repo:tag" reference for display.
func (i Image) Ref() string { return i.Repo + ":" + i.Tag }
