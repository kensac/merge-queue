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
			fmt.Sprintf("Batch %d on [`%s`](https://github.com/%s/tree/%s): %s. Testing commit `%s`%s.",
				batch.ID, batch.Branch, repository, batch.Branch, Numbers(batch.Entries), batch.Candidate.Short(), link),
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
	lines = append(lines, "", fmt.Sprintf(
		"Pushing to this branch removes it from the queue. `/queue dequeue` or removing `%s` takes it out.", queueLabel))
	return strings.Join(lines, "\n")
}

// DepartedComment is the status comment on a pull request that left the
// queue without landing.
func DepartedComment(reason DepartureReason, detail string) string {
	if detail != "" {
		detail = fmt.Sprintf(" (%s)", detail)
	}
	return strings.Join([]string{
		StatusCommentMarker,
		fmt.Sprintf("**Merge queue:** removed from the queue: %s%s.", reason.Text(), detail),
		"",
		"Fix it and label it again, or comment `/queue`, to requeue.",
	}, "\n")
}

// LandedComment is the status comment on an entry that landed squashed: the
// queue closes the pull request.
func LandedComment(batch *Batch, entry PullRequestNumber, repository string, base BranchName) string {
	return strings.Join([]string{
		StatusCommentMarker,
		fmt.Sprintf("**Merge queue:** landed on %s as https://github.com/%s/commit/%s in batch %d (with %s).",
			base, repository, batch.EntryCommits[entry], batch.ID, Numbers(batch.Entries)),
		"",
		fmt.Sprintf("Closing this pull request: its change is on %s as its own commit.", base),
	}, "\n")
}

// MergedComment is the status comment of an entry landed with a merge
// commit: GitHub already shows the pull request as merged.
func MergedComment(batch *Batch, entry PullRequestNumber, repository string, base BranchName) string {
	return strings.Join([]string{
		StatusCommentMarker,
		fmt.Sprintf("**Merge queue:** merged into %s by https://github.com/%s/commit/%s in batch %d (with %s).",
			base, repository, batch.EntryCommits[entry], batch.ID, Numbers(batch.Entries)),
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
