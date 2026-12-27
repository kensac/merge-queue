package domain_test

import (
	"os"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The queued and landed golden files are what the Python implementation
// (v1.x) wrote for the same views. The queue rewrites a comment only when its
// text's digest changes, so matching them byte for byte means switching
// implementations rewrites no comment. A departed comment is written once,
// as its entry leaves, and no digest of it is kept: its text is the queue's
// own, ending with the next step for its reason (usertext_test.go).
func TestStatusCommentsMatchTheirGoldenText(t *testing.T) {
	t.Parallel()
	batch := &domain.Batch{ID: 4, Branch: "merge-queue/batch-4", BatchBase: domain.CommitSHA(strings.Repeat("a", 40)),
		Candidate: domain.CommitSHA(strings.Repeat("b", 40)), Entries: []domain.PullRequestNumber{3, 9},
		EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{
			3: domain.CommitSHA(strings.Repeat("c", 40)), 9: domain.CommitSHA(strings.Repeat("d", 40)),
		}}
	cases := map[string]string{
		"queued-batch.md": domain.QueuedComment(domain.EntryView{Position: 1, Total: 3,
			Summary: "Testing in batch 4 (waiting on: check)", Batch: batch, CILink: "https://ci/run/1",
			Base: "main", Style: domain.SquashLanding},
			"o/r", "ready-to-merge"),
		"queued-waiting.md": domain.QueuedComment(domain.EntryView{Position: 3, Total: 3,
			Summary: "Queued, position 3 of 3; this PR's own checks are waiting on: check", OwnChecksPending: true},
			"o/r", "ready-to-merge"),
		"queued-ready.md": domain.QueuedComment(domain.EntryView{Position: 2, Total: 3, Summary: "Queued, position 2 of 3"},
			"o/r", "ready-to-merge"),
		"removed.md":       domain.DepartedComment(domain.EvictedFailedAlone, "failed: [check](https://ci/1)", "main", "ready-to-merge"),
		"removed-plain.md": domain.DepartedComment(domain.WithdrawnUnlabelled, "", "main", "ready-to-merge"),
		"landed.md":        domain.LandedComment(batch, 9, "o/r", "main"),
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

// A merge landing's comment is v2's own (v1 only squashed), so its golden
// text is not one the Python implementation wrote: it pins the text because
// the state keeps its digest too.
func TestTheMergedCommentMatchesItsGoldenText(t *testing.T) {
	t.Parallel()
	batch := &domain.Batch{ID: 4, Branch: "merge-queue/batch-4", Entries: []domain.PullRequestNumber{3, 9},
		EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{9: domain.CommitSHA(strings.Repeat("d", 40))}}
	want, err := os.ReadFile("testdata/merged.md")
	if err != nil {
		t.Fatal(err)
	}
	if got := domain.MergedComment(batch, 9, "o/r", "main"); got != string(want) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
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

// A queued entry's status comment, as the planner views it with the default
// base and landing, is still v1's text byte for byte, so the digests the
// state keeps still match and no comment is rewritten.
func TestTheDefaultSettingsKeepTheQueuedCommentsV1Text(t *testing.T) {
	t.Parallel()
	planner, err := domain.NewPlanner(domain.Settings{Base: "main", QueueLabel: "ready-to-merge",
		Ordering: "priority-fifo", Formation: "greedy"})
	if err != nil {
		t.Fatal(err)
	}
	state := domain.NewState()
	state.Entries[3] = &domain.Entry{PullRequest: 3, QueuedAt: "2026-01-01T00:00:00Z"}
	state.Entries[9] = &domain.Entry{PullRequest: 9, QueuedAt: "2026-01-01T00:00:01Z"}
	state.Batches = []*domain.Batch{{ID: 4, Branch: "merge-queue/batch-4",
		Candidate: domain.CommitSHA(strings.Repeat("b", 40)), Entries: []domain.PullRequestNumber{3, 9}}}
	snapshot := &domain.Snapshot{
		PullRequests: map[domain.PullRequestNumber]*domain.PullRequest{3: {Number: 3}, 9: {Number: 9}},
		BatchVerdicts: map[domain.BatchID]domain.Verdict{4: {Outcome: domain.Pending, Pending: []domain.CheckName{"check"},
			Newest: map[domain.CheckName]domain.Check{"check": {Name: "check", State: domain.CheckRunning, Link: "https://ci/run/1"}}}},
	}
	view, ok := planner.ViewEntry(state, snapshot, 3)
	if !ok {
		t.Fatal("entry 3 is not viewed as queued")
	}
	want, err := os.ReadFile("testdata/queued-batch.md")
	if err != nil {
		t.Fatal(err)
	}
	if got := domain.QueuedComment(view, "o/r", "ready-to-merge"); got != string(want) {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// The status comments name the configured base, and say what landing does to
// the pull request as the landing style says.
func TestStatusCommentsNameTheBaseAndTheLandingStyle(t *testing.T) {
	t.Parallel()
	onDevelop := func(pullRequest *domain.PullRequest) { pullRequest.BaseBranch = "develop" }
	for _, style := range []domain.LandingStyle{domain.SquashLanding, domain.MergeLanding} {
		t.Run(string(style), func(t *testing.T) {
			t.Parallel()
			queued := newFixture(t)
			queued.settings.Base, queued.settings.LandingStyle = "develop", style
			queued.pullRequest(1, onDevelop)
			queued.queued(1)
			queued.batch(&pending, 1)
			ending := map[domain.LandingStyle]string{
				domain.SquashLanding: "develop fast-forwards to it and this PR is closed with a link to its commit.",
				domain.MergeLanding:  "develop fast-forwards to it and this PR is shown as merged.",
			}[style]
			if body := statusComment(t, queued, 1); !strings.Contains(body, ending) {
				t.Errorf("queued comment does not end %q:\n%s", ending, body)
			}
			landing := newFixture(t)
			landing.settings.Base, landing.settings.LandingStyle = "develop", style
			landing.pullRequest(1, onDevelop)
			landing.queued(1)
			landing.batch(&passed, 1)
			body := statusComment(t, landing, 1)
			if strings.Contains(body, "main") || !strings.Contains(body, "develop") {
				t.Errorf("landed comment names the wrong base:\n%s", body)
			}
		})
	}
}

// statusComment is the status comment a reconcile of f writes on entry n.
func statusComment(t *testing.T, f *fixture, n domain.PullRequestNumber) string {
	t.Helper()
	plan, _ := f.plan()
	for _, action := range plan.Actions {
		if write, ok := action.(domain.WriteStatusComment); ok && write.Entry == n {
			return write.Body
		}
	}
	t.Fatalf("no status comment on %s in %v", n, plan.Actions)
	return ""
}
