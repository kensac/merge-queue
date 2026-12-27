package config

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

// Key documents one configuration key, for docs/configuration.md.
type Key struct {
	Table, Name string
	// Default is how the default reads: a TOML value, or a word (none,
	// measured, required, all) where the key has none.
	Default string
	Doc     string
	// Reasoned: a number that needs Name_reason beside it.
	Reasoned bool
}

// Reference documents every key, in the order of the reference. It is also
// the list of keys the parser accepts, so none goes undocumented; a test
// fails on a key here that the parser does not read.
var Reference = []Key{
	{"queue", "base", `"main"`, "The branch the queue lands on.", false},
	{"queue", "label", `"ready-to-merge"`, "Queues a pull request; removing it dequeues it.", false},
	{"queue", "hotfix_label", `"ready-to-merge:hotfix"`, "Queues a pull request at the front, ahead of every priority.", false},
	{"queue", "batch_branch_prefix", `"merge-queue/batch-"`, "Batch branches are this and the batch's number.", false},
	{"queue", "state_branch", `"merge-queue/state"`, "The branch holding the queue's state, outside the base's history.", false},
	{"queue", "state_path", `"state.json"`, "The state's file on the state branch.", false},
	{"queue", "landing", `"squash"`, "`squash` lands each pull request as one commit; `merge` keeps its commits under a merge commit.", false},
	{"queue", "ordering", `"priority-fifo"`, "`priority-fifo` serves by priority, then in queued order; `fifo` by queued order alone.", false},
	{"queue", "formation", `"greedy"`, "`greedy` batches every ready entry it may; `single` tests one at a time.", false},
	{"queue", "hotfix_preempts", "false", "A hotfix abandons the batches in flight to be tested first. Off, it is first in line for the next batch.", false},
	{"queue", "delete_head_branch", "true", "Delete a landed pull request's head branch, if it is in this repository.", false},
	{"queue", "command_associations", `["OWNER", "MEMBER", "COLLABORATOR"]`, "`/queue` comments are honoured from these author associations only, of GitHub's " + codeList(authorAssociations) + ". A `MEMBER` or `COLLABORATOR` also needs the triage role or above, which may label a pull request.", false},
	{"queue", "freeze_label", `"merge-queue:freeze"`, "While an open issue or pull request carries it (`/queue freeze`), the queue tests but lands nothing.", false},

	{"capacity", "runner_concurrency", strconv.Itoa(defaultRunnerConcurrency), "The runner jobs the plan runs at once. Batches tested at once are this over the jobs one batch's workflows run, measured each reconcile.", true},
	{"capacity", "concurrent_batches", "measured", "Batches tested at once, instead of measuring them.", true},
	{"capacity", "max_batch_size", "none", "Most pull requests in one batch. Unset, bisection bounds what a failed batch costs.", true},

	{"checks", "workflows", "required", "The workflows producing the required checks. They run on each batch's pull request; their jobs on the base are what a batch costs in runner slots.", false},
	{"checks", "sources", `["protection", "branch", "rulesets"]`, "Where the required checks are read from, every reconcile.", false},
	{"checks", "fallback", "none", "Required checks used only when no source reports any.", false},
	{"checks", "required", "none", "The required checks, listed instead of read from protection, for a repository without it. Not with `sources` or `fallback`.", false},
	{"checks", "after_land_dispatch", "none", "Workflows dispatched on the base after a landing, since a fast-forward with the workflow token starts none. Each needs a `workflow_dispatch` trigger.", false},
	{"checks", "retries", "0", "Reruns of a failed batch's failed checks before it is bisected; checks that then pass are recorded as flakes. At most " + strconv.Itoa(MaxFailedCheckRetries) + ".", true},
	{"checks", "optimistic", "false", "A later batch that passed lands the batches before it, whose candidates it holds.", false},
	{"checks", "pending_failure_depth", "0", "A failed batch waits while one of this many batches behind it may still pass and land it.", true},
	{"checks", "second_stage_workflows", "none", "Dispatched on a batch branch once every other required check passed there. With `second_stage_checks`.", false},
	{"checks", "second_stage_checks", "none", "The required checks the second stage reports. A pull request's own head is judged without them.", false},

	{"admission", "reject_patterns", "none", "Refuse a pull request whose title or body (its commit message on the base) matches one of these RE2 patterns.", false},

	{"batching", "wait", "none", "Hold a batch smaller than the bound this long for more entries, as a Go duration (`10m`). At most `" + wholeHours(MaxBatchWait) + "`.", true},
	{"batching", "own_checks", `"await"`, "`await` batches a pull request once its own required checks passed; `concurrent` batches it unless they failed, testing its batch alongside them; `supersede` does too, and cancels its own runs of `[checks] workflows` once it is batched, freeing their runners for the batch.", false},
	{"batching", "adaptive", "false", "Halve the batch size bound after a failed batch; grow it by one per landing.", false},
	{"batching", "isolate_label", "none", "A pull request carrying it is tested in a batch of its own.", false},
	{"batching", "isolate_paths", "none", "A pull request changing a path matching one of these globs (`**` spans directories) is tested alone.", false},

	{"priority", "levels", "none", "Named priority levels and their numbers from " + strconv.Itoa(domain.MinPriorityLevel) + " to " + strconv.Itoa(domain.MaxPriorityLevel) + ", higher served first, like `{ high = 5, low = -5 }`; each is a label, set with `/queue priority <level>`. Level names, like labels, are matched without regard to case, so two that differ only in case are refused.", false},
	{"priority", "label_prefix", `"priority:"`, "A level's label is this and its name.", false},

	{"lanes", "paths", "none", "Lanes by glob, like `{ web = [\"web/**\"] }`. A batch only holds one lane's pull requests.", false},
	{"lanes", "command", "none", "A command, run with `sh` in the base's checkout, reading the changed files on standard input and printing the lanes. A run is stopped after a minute, and a command that fails or runs out of time fails the reconcile. Not with `paths`.", false},

	{"dashboard", "issue", "false", "Keep an issue up to date with the queue, the batches testing, what landed and was evicted, and charts, with boxes to tick that act on the queue (the trigger they need: README).", false},
	{"dashboard", "label", `"merge-queue:dashboard"`, "The dashboard issue's label.", false},

	{"notify", "slack", "none", "The environment variable holding a Slack incoming-webhook URL.", false},
	{"notify", "discord", "none", "The environment variable holding a Discord webhook URL.", false},
	{"notify", "ntfy", "none", "The environment variable holding an ntfy topic URL.", false},
	{"notify", "ntfy_token", "none", "The environment variable holding an ntfy access token. Unset in the action step, ntfy is sent nothing and the reconcile warns.", false},
	{"notify", "webhook", "none", "The environment variable holding a URL that receives signed JSON.", false},
	{"notify", "webhook_secret", "none", "The environment variable holding the secret signing the webhook's body (`X-Merge-Queue-Signature-256`). Unset in the action step, the webhook is sent nothing and the reconcile warns.", false},
	{"notify", "events", "all", "The events sent: " + codeList(notify.EventKinds) + ".", false},
}

// codeList sets values as code, for a key's documentation.
func codeList(values []string) string {
	return "`" + strings.Join(values, "`, `") + "`"
}

// Known is every key the parser accepts, by table.
func Known() map[string][]string { return known }

// ReferenceMarkdown is docs/configuration.md.
func ReferenceMarkdown() string {
	var b strings.Builder
	b.WriteString("<!-- Generated from internal/config/reference.go by\n")
	b.WriteString("     go test ./internal/config -run TestTheReferenceIsCurrent -update. Do not edit. -->\n\n")
	b.WriteString("# Configuration reference\n\n")
	b.WriteString("Every key of `.github/merge-queue.toml`. ")
	b.WriteString("A number marked *needs a reason* is refused without `<key>_reason` beside it, saying why that number: ")
	b.WriteString("a limit cannot be picked and forgotten. ")
	b.WriteString("[`examples/merge-queue.toml`](../examples/merge-queue.toml) is a commented starting point.\n")
	table := ""
	for _, key := range Reference {
		if key.Table != table {
			table = key.Table
			fmt.Fprintf(&b, "\n## [%s]\n\n| key | default | |\n|---|---|---|\n", table)
		}
		doc := key.Doc
		if key.Reasoned {
			doc += " *Needs a reason.*"
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", key.Name, defaultCell(key.Default), doc)
	}
	return b.String()
}

// defaultCell sets a default that is a TOML value as code, and leaves one
// that is a word as prose.
func defaultCell(value string) string {
	switch value {
	case "none", "measured", "required", "all":
		return value
	}
	return "`" + value + "`"
}
