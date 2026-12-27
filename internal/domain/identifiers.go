// Package domain is the merge queue's pure core: the concepts of
// docs/design.md as types, and the planner that turns a State and a Snapshot
// into a Plan of Actions. Nothing here talks to GitHub or git.
package domain

import (
	"fmt"
	"strings"
)

// PullRequestNumber identifies a pull request in the repository.
type PullRequestNumber int

func (n PullRequestNumber) String() string { return fmt.Sprintf("#%d", int(n)) }

// BatchID identifies a batch. IDs grow with every state written; a
// reconcile that stopped before writing its state leaves its IDs to be
// reused by the next.
type BatchID int

// CommitSHA is a commit's full object name.
type CommitSHA string

// shortSHALength is how many characters a commit's abbreviated name keeps:
// git's default abbreviation, and what GitHub shows.
const shortSHALength = 7

// Short is the commit's abbreviated name.
func (c CommitSHA) Short() string {
	if len(c) > shortSHALength {
		return string(c[:shortSHALength])
	}
	return string(c)
}

// BranchName is a branch's name, without refs/heads/.
type BranchName string

// CheckName is the name a check is reported under (its context).
type CheckName string

// CommentID identifies an issue comment.
type CommentID int64

// CheckRunID identifies one check run.
type CheckRunID int64

// WorkflowRunID identifies one GitHub Actions workflow run.
type WorkflowRunID int64

// LabelName is a label's name.
type LabelName string

// Is reports whether two names name the same label: GitHub matches label
// names without regard to case.
func (l LabelName) Is(other LabelName) bool { return strings.EqualFold(string(l), string(other)) }

// Numbers renders pull request numbers as "#1, #2".
func Numbers(entries []PullRequestNumber) string {
	parts := make([]string, len(entries))
	for i, number := range entries {
		parts[i] = number.String()
	}
	return strings.Join(parts, ", ")
}

// IssueNumber is an issue's (or a pull request's) number, as an issue.
type IssueNumber int

func (n IssueNumber) String() string { return fmt.Sprintf("#%d", int(n)) }
