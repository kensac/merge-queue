// Package examples holds the documented setup: the calling workflow and the
// configuration a repository copies. `merge-queue init` writes its files from
// these, so what the command writes and what the documentation shows are one
// text.
package examples

import _ "embed" // the examples are embedded as they are

// Workflow is examples/merge-queue.yml, the workflow that calls the queue.
//
//go:embed merge-queue.yml
var Workflow string

// Configuration is examples/merge-queue.toml.
//
//go:embed merge-queue.toml
var Configuration string
