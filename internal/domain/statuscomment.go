package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// StatusCommentMarker identifies the queue's status comment among a pull
// request's comments, so it is edited rather than duplicated.
const StatusCommentMarker = "<!-- merge-queue-status -->"

// EntryView is what one entry's status says: where it stands in the queue.
type EntryView struct {
	Position int
	Total    int
	Summary  string
	// Batch is the batch testing the entry, if any, and CILink its CI.
	Batch  *Batch
	CILink string
	// OwnChecksPending: the entry waits for its own checks to pass.
	OwnChecksPending bool
	// QueueLabels are the queue labels the pull request carries: removing
	// them is what takes it out. Empty reads as the queue label alone.
	QueueLabels []LabelName
	// Freezes freeze the queue.
	Freezes []Freeze
	// Base is the base branch and Style the landing style, for saying what
	// landing does.
	Base  BranchName
	Style LandingStyle
}

// QueuedComment is the status comment on a queued entry.
//
// With the default base and landing (main, squash), its text is v1's, word
// for word: the state records a digest of the comment last written, so the
// same text is not rewritten after a switch.
func QueuedComment(view EntryView, repository string, queueLabel LabelName) string {
	lines := []string{StatusCommentMarker, fmt.Sprintf("**Merge queue:** %s.", view.Summary), ""}
	switch {
	case view.Batch != nil:
		link := ""
		if view.CILink != "" {
			link = fmt.Sprintf(" ([CI](%s))", view.CILink)
		}
		batch := view.Batch
		landed := "closed with a link to its commit"
		if view.Style == MergeLanding {
			landed = "shown as merged"
		}
		lines = append(lines,
			fmt.Sprintf("Batch %d on [`%s`](%s): %s. Testing commit `%s`%s.", batch.ID, batch.Branch,
				repositoryURL(repository, "tree", string(batch.Branch)), Numbers(batch.Entries), batch.Candidate.Short(), link),
			"",
			fmt.Sprintf("When the required checks pass on that commit, %s fast-forwards to it and this PR is %s.",
				view.Base, landed))
	case view.OwnChecksPending:
		lines = append(lines, "It joins a batch once its own required checks pass on its head.")
	default:
		lines = append(lines, "It joins the next batch when the queue has a free batch slot.")
	}
	if len(view.Freezes) > 0 {
		lines = append(lines, "", FreezeNote(view.Freezes))
	}
	// The labels it carries, not always the queue label: a hotfix told to
	// remove a label it does not have would stay queued.
	carried := "`" + string(queueLabel) + "`"
	if len(view.QueueLabels) > 0 {
		quoted := make([]string, len(view.QueueLabels))
		for i, label := range view.QueueLabels {
			quoted[i] = "`" + string(label) + "`"
		}
		carried = strings.Join(quoted, " and ")
	}
	lines = append(lines, "", fmt.Sprintf(
		"Pushing to this branch removes it from the queue. `/queue dequeue` or removing %s takes it out.", carried))
	return strings.Join(lines, "\n")
}

// DepartedComment is the status comment on a pull request that left the
// queue without landing: why, and what to do about it (NextStep).
func DepartedComment(reason DepartureReason, detail string, base BranchName, queueLabel LabelName) string {
	if detail != "" {
		detail = fmt.Sprintf(" (%s)", detail)
	}
	return strings.Join([]string{
		StatusCommentMarker,
		fmt.Sprintf("**Merge queue:** removed from the queue: %s%s.", reason.Text(), detail),
		"",
		NextStep(reason, base, queueLabel),
	}, "\n")
}

// LandedComment is the status comment on an entry that landed squashed: the
// queue closes the pull request.
func LandedComment(batch *Batch, entry PullRequestNumber, repository string, base BranchName) string {
	return strings.Join([]string{
		StatusCommentMarker,
		fmt.Sprintf("**Merge queue:** landed on %s as %s in batch %d (with %s).",
			base, commitURL(repository, batch.EntryCommits[entry]), batch.ID, Numbers(batch.Entries)),
		"",
		fmt.Sprintf("Closing this pull request: its change is on %s as its own commit.", base),
	}, "\n")
}

// MergedComment is the status comment of an entry landed with a merge
// commit: GitHub already shows the pull request as merged.
func MergedComment(batch *Batch, entry PullRequestNumber, repository string, base BranchName) string {
	return strings.Join([]string{
		StatusCommentMarker,
		fmt.Sprintf("**Merge queue:** merged into %s by %s in batch %d (with %s).",
			base, commitURL(repository, batch.EntryCommits[entry]), batch.ID, Numbers(batch.Entries)),
	}, "\n")
}

// statusDigestLength is how many hexadecimal digits of a text's SHA-256 a
// digest keeps: 64 bits, plenty to tell one text from the one before it. The
// state holds digests of this length, so another length would rewrite every
// status comment and the dashboard once.
const statusDigestLength = 16

// StatusDigest is the digest the state keeps of a status comment's text.
func StatusDigest(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])[:statusDigestLength]
}

// maxCommitStatusDescription is how many characters of a commit status's
// description GitHub keeps.
const maxCommitStatusDescription = 140

// ellipsis ends a description that was cut short.
const ellipsis = "..."

// CommitStatusDescription fits a description in the characters GitHub keeps
// (maxCommitStatusDescription).
func CommitStatusDescription(text string) string {
	runes := []rune(text)
	if len(runes) <= maxCommitStatusDescription {
		return text
	}
	return string(runes[:maxCommitStatusDescription-len(ellipsis)]) + ellipsis
}
