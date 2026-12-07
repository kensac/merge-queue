package domain_test

import (
	"os"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The golden files are what the Python implementation (v1.x) wrote for the
// same views. The queue rewrites a comment only when its text's digest
// changes, so matching them byte for byte means switching implementations
// rewrites no comment.
func TestStatusCommentsMatchTheirGoldenText(t *testing.T) {
	t.Parallel()
	batch := &domain.Batch{ID: 4, Branch: "merge-queue/batch-4", BatchBase: domain.CommitSHA(strings.Repeat("a", 40)),
		Candidate: domain.CommitSHA(strings.Repeat("b", 40)), Entries: []domain.PullRequestNumber{3, 9},
		EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{
			3: domain.CommitSHA(strings.Repeat("c", 40)), 9: domain.CommitSHA(strings.Repeat("d", 40)),
		}}
	cases := map[string]string{
		"queued-batch.md": domain.QueuedComment(domain.EntryView{Position: 1, Total: 3,
			Summary: "Testing in batch 4 (waiting on: check)", Batch: batch, CILink: "https://ci/run/1"},
			"o/r", "ready-to-merge"),
		"queued-waiting.md": domain.QueuedComment(domain.EntryView{Position: 3, Total: 3,
			Summary: "Queued, position 3 of 3; this PR's own checks are waiting on: check", OwnChecksPending: true},
			"o/r", "ready-to-merge"),
		"queued-ready.md": domain.QueuedComment(domain.EntryView{Position: 2, Total: 3, Summary: "Queued, position 2 of 3"},
			"o/r", "ready-to-merge"),
		"removed.md":       domain.DepartedComment(domain.EvictedFailedAlone, "failed: [check](https://ci/1)"),
		"removed-plain.md": domain.DepartedComment(domain.WithdrawnUnlabelled, ""),
		"landed.md":        domain.LandedComment(batch, 9, "o/r"),
	}
	for name, got := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want, err := os.ReadFile("testdata/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestACommitStatusDescriptionKeeps140Characters(t *testing.T) {
	t.Parallel()
	got := domain.CommitStatusDescription(strings.Repeat("é", 200))
	if len([]rune(got)) != 140 || !strings.HasSuffix(got, "...") {
		t.Fatalf("description = %q", got)
	}
	if got := domain.CommitStatusDescription("short"); got != "short" {
		t.Fatalf("description = %q", got)
	}
}

// Every departure reason reads as the end of "removed from the queue: ...",
// and says whether the queue decided it.
func TestEveryDepartureReasonHasTextAndAKind(t *testing.T) {
	t.Parallel()
	for _, reason := range domain.WithdrawalReasons {
		if reason.Evicted() || reason.Text() == "" {
			t.Errorf("withdrawal %q", reason)
		}
	}
	for _, reason := range domain.EvictionReasons {
		if !reason.Evicted() || reason.Text() == "" {
			t.Errorf("eviction %q", reason)
		}
	}
}
