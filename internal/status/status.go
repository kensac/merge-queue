// Package status writes the text of the status comment the queue keeps on
// each pull request.
package status

import (
	"fmt"
	"strings"

	"github.com/kensac/merge-queue/internal/engine"
	"github.com/kensac/merge-queue/internal/model"
)

// Marker identifies the queue's status comment among a pull request's
// comments, so it is edited rather than duplicated.
const Marker = "<!-- merge-queue-status -->"

func batchLine(batch *model.Batch, repository, run string) string {
	runText := ""
	if run != "" {
		runText = fmt.Sprintf(" ([CI](%s))", run)
	}
	return fmt.Sprintf("Batch %d on [`%s`](https://github.com/%s/tree/%s): %s. Testing commit `%s`%s.",
		batch.ID, batch.Branch, repository, batch.Branch, engine.Refs(batch.PRs), engine.Short(batch.Head), runText)
}

// Queued is the comment on a pull request in the queue. run links the CI of
// its batch, when it has one.
func Queued(view engine.View, repository, run, label string) string {
	lines := []string{Marker, fmt.Sprintf("**Merge queue:** %s.", view.Summary), ""}
	switch {
	case view.Batch != nil:
		lines = append(lines,
			batchLine(view.Batch, repository, run),
			"",
			"When the required checks pass on that commit, main fast-forwards to it and this "+
				"PR is closed with a link to its commit.")
	case view.Waiting != nil:
		lines = append(lines, "It joins a batch once its own required checks pass on its head.")
	default:
		lines = append(lines, "It joins the next batch when the queue has a free batch slot.")
	}
	lines = append(lines, "", fmt.Sprintf(
		"Pushing to this branch removes it from the queue. `/queue dequeue` or removing `%s` takes it out.", label))
	return strings.Join(lines, "\n")
}

// Removed is the comment on a pull request that left the queue.
func Removed(effect engine.Dequeued) string {
	detail := ""
	if effect.Detail != "" {
		detail = fmt.Sprintf(" (%s)", effect.Detail)
	}
	return strings.Join([]string{
		Marker,
		fmt.Sprintf("**Merge queue:** removed from the queue: %s%s.", effect.Reason, detail),
		"",
		"Fix it and label it again, or comment `/queue`, to requeue.",
	}, "\n")
}

// Landed is the comment on a pull request that landed.
func Landed(effect engine.Landed, number int, repository string) string {
	return strings.Join([]string{
		Marker,
		fmt.Sprintf("**Merge queue:** landed on main as https://github.com/%s/commit/%s in batch %d (with %s).",
			repository, effect.Batch.Commits[number], effect.Batch.ID, engine.Refs(effect.Batch.PRs)),
		"",
		"Closing this pull request: its change is on main as its own commit.",
	}, "\n")
}

// Short is a commit status description: GitHub keeps 140 characters.
func Short(text string) string {
	runes := []rune(text)
	if len(runes) <= 140 {
		return text
	}
	return string(runes[:137]) + "..."
}
