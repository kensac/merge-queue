package executor_test

// The dry run's promise, held against the fake GitHub and real git: a dry
// run changes nothing outside the clone it builds in (no request that
// writes, no ref of the repository, not the saved state, no notification).
// dryrun_story_test.go holds it at every point of a queue's life.

import (
	"context"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/executor"
)

// countingNotifier counts the notifications [notify] would have sent.
type countingNotifier struct{ sent int }

func (n *countingNotifier) Notify(context.Context, []domain.Event) error {
	n.sent++
	return nil
}

// outside is everything a dry run could change outside its clone.
type outside struct {
	// writes is how many writing requests GitHub has answered.
	writes int
	// refs is every ref of the repository with its commit: a push goes
	// straight to git, past the API.
	refs string
	// state is the saved state file.
	state string
	// notified is how many notifications were sent.
	notified int
}

func (w *world) outside() outside {
	w.t.Helper()
	seen := outside{
		writes: len(w.gh.Writes()),
		refs:   testOutput(w.t, w.remote.Bare, "for-each-ref", "--format=%(refname) %(objectname)"),
		state:  w.gh.StateFile(),
	}
	if notifier, counting := w.notifier.(*countingNotifier); counting {
		seen.notified = notifier.sent
	}
	return seen
}

// unchangedSince fails the test if anything outside the clone changed since
// before, saying what a dry run of what wrote.
func (w *world) unchangedSince(before outside, what string) {
	w.t.Helper()
	after := w.outside()
	if after.writes != before.writes {
		w.t.Fatalf("a dry run of %s wrote: %v", what, w.gh.Writes()[before.writes:])
	}
	if after.refs != before.refs {
		w.t.Fatalf("a dry run of %s moved a ref:\nbefore:\n%s\nafter:\n%s", what, before.refs, after.refs)
	}
	if after.state != before.state {
		w.t.Fatalf("a dry run of %s saved the state:\n%s", what, after.state)
	}
	if after.notified != before.notified {
		w.t.Fatalf("a dry run of %s sent a notification", what)
	}
}

// dryRun reconciles in a dry run and returns what it would write, failing
// the test if it changed anything. The clock is put back, so the reconcile
// after it plans at the same instant.
func (w *world) dryRun() []string {
	w.t.Helper()
	clock, before := w.clock, w.outside()
	report, err := w.executor(true).Reconcile(context.Background())
	w.clock = clock
	if err != nil || len(report.Errors) > 0 {
		w.t.Fatalf("the dry run failed: %v %v", err, report.Errors)
	}
	w.unchangedSince(before, "a reconcile")
	return report.Writes
}

// The command job takes --dry-run too. Every command and every box of the
// dashboard is read, judged and logged, and nothing is written: no label, no
// reply, no reaction, no status comment, no dispatch, and the boxes stay
// ticked.
func TestADryRunOfACommandWritesNothing(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.config.Settings.PriorityLevels = map[string]int{"high": 10}
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, file("b.txt"))
	w.gh.AddIssue(50, "Release", "merge-queue:freeze")
	w.gh.AddIssue(51, "Another release")
	w.reconcileOK()
	if w.state().Entries[1] == nil {
		t.Fatalf("#1 is not queued:\n%s", w.output)
	}
	onIssue := func(event executor.CommentEvent) executor.CommentEvent {
		event.Issue.PullRequest = nil
		return event
	}
	comments := map[string]executor.CommentEvent{
		"/queue on a pull request not queued": commentEvent(2, "/queue", "OWNER"),
		"/queue hotfix":                       commentEvent(2, "/queue hotfix", "MEMBER"),
		"/queue priority":                     commentEvent(1, "/queue priority high", "OWNER", label),
		"/queue priority with no such level":  commentEvent(1, "/queue priority urgent", "OWNER", label),
		"/queue dequeue":                      commentEvent(1, "/queue dequeue", "OWNER", label),
		"/queue status":                       commentEvent(1, "/queue status", "OWNER", label),
		"an unknown command":                  commentEvent(1, "/queue sideways", "OWNER", label),
		"/queue freeze on an issue":           onIssue(commentEvent(51, "/queue freeze", "OWNER")),
		"/queue unfreeze on an issue":         onIssue(commentEvent(50, "/queue unfreeze", "OWNER", "merge-queue:freeze")),
	}
	for name, event := range comments {
		before := w.outside()
		if err := w.command(w.executor(true), event, "merge-queue.yml"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		w.unchangedSince(before, name)
	}

	// A person ticks every box of the dashboard; the edit is theirs, and
	// the dry run leaves it as they made it.
	issue := w.dashboard()
	if !strings.Contains(issue.Body, "mq:action=dequeue pr=1 ") || !strings.Contains(issue.Body, "mq:action=unfreeze") {
		t.Fatalf("the dashboard offers too few boxes for this test:\n%s", issue.Body)
	}
	issue.Body = strings.ReplaceAll(issue.Body, "- [ ]", "- [x]")
	var event executor.IssueEvent
	event.Action, event.Issue.Number, event.Issue.Body, event.Sender.Login = "edited", issue.Number, issue.Body, "owner"
	for _, name := range issue.Labels {
		event.Issue.Labels = append(event.Issue.Labels, struct {
			Name string `json:"name"`
		}{name})
	}
	before := w.outside()
	if err := w.executor(true).ApplyDashboardEdit(context.Background(), event, "merge-queue.yml"); err != nil {
		t.Fatal(err)
	}
	w.unchangedSince(before, "the dashboard's boxes")
	if w.dashboard().Body != event.Issue.Body {
		t.Fatalf("a dry run of the dashboard's boxes rewrote the dashboard:\n%s", w.dashboard().Body)
	}
}
