package executor_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/executor"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
)

const dashboardLabel = "merge-queue:dashboard"

// dashboardWorld is a world keeping a dashboard issue, with an owner who can
// tick its boxes and a reader who cannot.
func dashboardWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, "[dashboard]\nissue = true\n")
	w.gh.Permissions["owner"] = "admin"
	w.gh.Permissions["maintainer"] = "maintain"
	w.gh.Permissions["reader"] = "read"
	return w
}

func (w *world) dashboard() *fakegithub.PullRequest {
	w.t.Helper()
	for _, number := range sortedPRs(w.gh) {
		if issue := w.gh.PullRequests[number]; issue.Issue && slices.Contains(issue.Labels, dashboardLabel) {
			return issue
		}
	}
	w.t.Fatal("no dashboard issue")
	return nil
}

// tick has sender tick the dashboard's boxes whose markers contain each of
// boxes, as an edit of the issue, and runs the command job on the event.
func (w *world) tick(sender string, boxes ...string) error {
	w.t.Helper()
	issue := w.dashboard()
	lines := strings.Split(issue.Body, "\n")
	for _, box := range boxes {
		found := false
		for i, line := range lines {
			if strings.Contains(line, box) && strings.HasPrefix(strings.TrimSpace(line), "- [ ]") {
				lines[i] = strings.Replace(line, "- [ ]", "- [x]", 1)
				found = true
			}
		}
		if !found {
			w.t.Fatalf("no box %q on the dashboard:\n%s", box, issue.Body)
		}
	}
	issue.Body = strings.Join(lines, "\n")
	var event executor.IssueEvent
	event.Action = "edited"
	event.Issue.Number = issue.Number
	event.Issue.Body = issue.Body
	for _, label := range issue.Labels {
		event.Issue.Labels = append(event.Issue.Labels, struct {
			Name string `json:"name"`
		}{label})
	}
	event.Sender.Login = sender
	dispatches := len(w.gh.Dispatches)
	err := w.executor(false).ApplyDashboardEdit(context.Background(), event, "merge-queue.yml")
	if strings.Contains(w.dashboard().Body, "- [x]") {
		w.t.Fatalf("a box is still ticked:\n%s", w.dashboard().Body)
	}
	w.dispatched = len(w.gh.Dispatches) > dispatches
	return err
}

func TestReconcileNowDispatchesAReconcile(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.reconcileOK()
	if err := w.tick("owner", "mq:action=reconcile "); err != nil || !w.dispatched {
		t.Fatalf("dispatched %v: %v", w.dispatched, err)
	}
}

func TestFreezingAndUnfreezingFromTheDashboard(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	if err := w.tick("maintainer", "mq:action=freeze "); err != nil || !w.dispatched {
		t.Fatalf("dispatched %v: %v", w.dispatched, err)
	}
	if !slices.Contains(w.dashboard().Labels, "merge-queue:freeze") {
		t.Fatalf("labels %v", w.dashboard().Labels)
	}
	w.gh.AddIssue(70, "Release", "merge-queue:freeze")
	for range 3 {
		w.reconcileOK()
		w.ci()
	}
	w.reconcileOK()
	if len(w.landed()) != 0 || !strings.Contains(w.dashboard().Body, "Unfreeze the queue (frozen by #") {
		t.Fatalf("landed %v while frozen; dashboard:\n%s", w.landed(), w.dashboard().Body)
	}
	if err := w.tick("owner", "mq:action=unfreeze"); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(w.gh.PullRequests[70].Labels, "merge-queue:freeze") ||
		slices.Contains(w.dashboard().Labels, "merge-queue:freeze") {
		t.Fatalf("a freeze is left")
	}
	w.settle(3)
	if !slices.Equal(w.landed(), []int{1}) {
		t.Fatalf("landed %v once unfrozen", w.landed())
	}
}

func TestRemovingAndHotfixingQueuedPullRequestsAtOnce(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, file("b.txt"), label)
	w.reconcileOK()
	if err := w.tick("owner", "mq:action=dequeue pr=1 ", "mq:action=hotfix pr=2 "); err != nil {
		t.Fatal(err)
	}
	if labels := w.gh.PullRequests[1].Labels; len(labels) != 0 {
		t.Fatalf("#1 labels %v", labels)
	}
	if labels := w.gh.PullRequests[2].Labels; !slices.Contains(labels, "ready-to-merge:hotfix") {
		t.Fatalf("#2 labels %v", labels)
	}
	w.reconcileOK()
	if body := w.dashboard().Body; strings.Contains(body, "pr=1 ") || !strings.Contains(body, "🔥 hotfix") &&
		!strings.Contains(body, "[#2](") {
		t.Fatalf("dashboard:\n%s", body)
	}
}

func TestRequeueingAnEvictedPullRequest(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.openPullRequest(1, map[string]string{"a.txt": Broken}, label)
	w.settle(8)
	if body := w.dashboard().Body; !strings.Contains(body, "- [ ] Requeue [#1]") {
		t.Fatalf("dashboard:\n%s", body)
	}
	if err := w.tick("owner", "mq:action=requeue pr=1 "); err != nil || !w.dispatched {
		t.Fatalf("dispatched %v: %v", w.dispatched, err)
	}
	if !slices.Contains(w.gh.PullRequests[1].Labels, label) {
		t.Fatalf("#1 labels %v", w.gh.PullRequests[1].Labels)
	}
	w.reconcileOK()
	if body := w.dashboard().Body; strings.Contains(body, "Requeue [#1]") {
		t.Fatalf("a requeued pull request is still offered for requeueing:\n%s", body)
	}
}

func TestBoxesTickedWithoutWriteAccessAreOnlyUnticked(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	for _, sender := range []string{"reader", "stranger"} {
		if err := w.tick(sender, "mq:action=dequeue pr=1 ", "mq:action=freeze "); err != nil || w.dispatched {
			t.Fatalf("%s: dispatched %v: %v", sender, w.dispatched, err)
		}
		if !slices.Contains(w.gh.PullRequests[1].Labels, label) || slices.Contains(w.dashboard().Labels, "merge-queue:freeze") {
			t.Fatalf("%s's ticks were obeyed", sender)
		}
	}
}

// A dry run of a ticked box changes no label, leaves the box ticked and
// dispatches nothing.
func TestADryRunOfATickedBoxWritesNothing(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	issue := w.dashboard()
	var event executor.IssueEvent
	event.Action = "edited"
	event.Issue.Number = issue.Number
	event.Issue.Body = strings.ReplaceAll(issue.Body, "- [ ]", "- [x]")
	for _, label := range issue.Labels {
		event.Issue.Labels = append(event.Issue.Labels, struct {
			Name string `json:"name"`
		}{label})
	}
	event.Sender.Login = "owner"
	issue.Body = event.Issue.Body
	before := len(w.gh.Writes())
	if err := w.executor(true).ApplyDashboardEdit(context.Background(), event, "merge-queue.yml"); err != nil {
		t.Fatal(err)
	}
	if writes := w.gh.Writes()[before:]; len(writes) != 0 {
		t.Fatalf("a dry run wrote: %v", writes)
	}
}

func TestAnUnknownTickedBoxIsUntickedAndIgnored(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.reconcileOK()
	issue := w.dashboard()
	issue.Body += "\n- [ ] Launch <!-- mq:action=launch -->"
	if err := w.tick("owner", "mq:action=launch"); err != nil || w.dispatched {
		t.Fatalf("dispatched %v: %v", w.dispatched, err)
	}
}

func TestAnEditOfAnotherIssueOrWithoutTicksDoesNothing(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	w.reconcileOK()
	writes := len(w.gh.Writes())
	var event executor.IssueEvent
	event.Action = "edited"
	event.Issue.Number = 999
	event.Issue.Body = "- [x] Reconcile now <!-- mq:action=reconcile -->"
	event.Sender.Login = "owner"
	if err := w.executor(false).ApplyDashboardEdit(context.Background(), event, "merge-queue.yml"); err != nil {
		t.Fatal(err)
	}
	if err := w.tick("owner"); err != nil {
		t.Fatal(err)
	}
	if got := w.gh.Writes()[writes:]; len(got) != 0 {
		t.Fatalf("writes %v", got)
	}
}

// With two open dashboard issues, the queue keeps the one GitHub lists
// first, the newest. A dashboard issue is one the queue wrote: it carries
// the marker as well as the label.
func TestTheNewestOfTwoDashboardIssuesIsKept(t *testing.T) {
	t.Parallel()
	w := dashboardWorld(t)
	older := w.gh.AddIssue(20, "Merge queue dashboard", dashboardLabel)
	newer := w.gh.AddIssue(21, "Merge queue dashboard", dashboardLabel)
	older.Body, newer.Body = domain.DashboardMarker, domain.DashboardMarker
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	if older.Body != domain.DashboardMarker || !strings.Contains(newer.Body, "#1") {
		t.Fatalf("#20 says %q; #21 says %q", older.Body, newer.Body)
	}
}
