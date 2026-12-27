package executor_test

import (
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/statestore"
)

// /queue status on a pull request the queue does not hold has no status
// comment to rewrite: it is answered, not just acknowledged.
func TestStatusOnAPullRequestThatIsNotQueuedSaysSo(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, file("a.txt"))
	if err := w.command(w.executor(false), commentEvent(7, "/queue status", "OWNER"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	comments := w.gh.CommentsOn(7)
	if len(comments) != 1 || !strings.Contains(comments[0], "not in the queue") ||
		!strings.Contains(comments[0], "label it `ready-to-merge`, or comment `/queue`") {
		t.Fatalf("comments = %v", comments)
	}
	if len(w.gh.Dispatches) != 0 {
		t.Fatalf("dispatches = %v", w.gh.Dispatches)
	}
}

// A dry run of /queue status writes neither the comment nor the commit
// status, like every other write of a dry run.
func TestADryRunOfStatusWritesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, file("a.txt"), "ready-to-merge")
	state := domain.NewState()
	state.Entries[7] = &domain.Entry{
		PullRequest: 7, QueuedHead: domain.CommitSHA(w.gh.PullRequests[7].Head), QueuedAt: "2026-01-01T00:00:00+00:00",
	}
	dryRun := w.executor(true)
	dryRun.Store = statestore.NewMemory(state)
	if err := w.command(dryRun, commentEvent(7, "/queue status", "OWNER"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	if writes := w.gh.Writes(); len(writes) != 0 {
		t.Fatalf("a dry run wrote: %v", writes)
	}
}

// With no [priority] levels, /queue priority is answered with where levels
// come from, not with `none` as the only level to choose.
func TestPriorityOnAQueueWithoutLevelsSaysThereAreNone(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, file("a.txt"))
	if err := w.command(w.executor(false), commentEvent(7, "/queue priority high", "OWNER"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	comments := w.gh.CommentsOn(7)
	if len(comments) != 1 || !strings.Contains(comments[0], "no priority levels") ||
		!strings.Contains(comments[0], "[priority] levels") || strings.Contains(comments[0], "one of") {
		t.Fatalf("comments = %v", comments)
	}
	if labels := w.gh.PullRequests[7].Labels; len(labels) != 0 {
		t.Fatalf("labels = %v", labels)
	}
}
