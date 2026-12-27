package executor_test

import (
	"strings"
	"testing"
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
