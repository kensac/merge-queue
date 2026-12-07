package domain

import (
	"fmt"
	"slices"
	"strings"
)

// Freeze is an open issue or pull request carrying the freeze label
// ([queue] freeze_label): while there is one, the queue lands nothing. It
// keeps testing, so it lands at once when the last freeze ends, by removing
// the label (`/queue unfreeze`) or closing the issue.
type Freeze struct {
	Issue IssueNumber
	Title string
}

// QueueFrozen is the queue becoming frozen, or frozen by more issues.
type QueueFrozen struct{ Freezes []Freeze }

// QueueUnfrozen is the last freeze ending.
type QueueUnfrozen struct{}

// Describe implements Event.
func (e QueueFrozen) Describe() string {
	return "froze the queue for " + freezers(e.Freezes) + ": it lands nothing until each is unfrozen or closed"
}

// Describe implements Event.
func (QueueUnfrozen) Describe() string { return "unfroze the queue: the last freeze ended" }

// noticeFreezes records the freezes starting and the last one ending, against
// the issues the state last saw freezing it.
func (r *Reconciliation) noticeFreezes() {
	issues := make([]IssueNumber, len(r.snapshot.Freezes))
	for i, freeze := range r.snapshot.Freezes {
		issues[i] = freeze.Issue
	}
	slices.Sort(issues)
	switch {
	case slices.Equal(issues, r.state.Frozen):
		return
	case len(issues) == 0:
		r.record(QueueUnfrozen{})
	case slices.ContainsFunc(issues, func(issue IssueNumber) bool { return !slices.Contains(r.state.Frozen, issue) }):
		r.record(QueueFrozen{Freezes: r.snapshot.Freezes})
	}
	r.state.Frozen = issues
}

func freezers(freezes []Freeze) string {
	names := make([]string, len(freezes))
	for i, freeze := range freezes {
		names[i] = fmt.Sprintf("%s (%s)", freeze.Issue, freeze.Title)
	}
	return strings.Join(names, ", ")
}

// FreezeNote is the line a status comment adds while the queue is frozen.
func FreezeNote(freezes []Freeze) string {
	return "The queue is frozen by " + freezers(freezes) +
		": it lands nothing until each is unfrozen (`/queue unfreeze` there) or closed."
}
