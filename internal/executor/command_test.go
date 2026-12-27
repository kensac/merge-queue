package executor_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/executor"
	"github.com/kensac/merge-queue/v2/internal/notify"
	"github.com/kensac/merge-queue/v2/internal/statestore"
)

func commentEvent(number int, body string, association string) executor.CommentEvent {
	var event executor.CommentEvent
	event.Action = "created"
	event.Issue.Number = number
	event.Issue.PullRequest = &struct {
		URL string `json:"url"`
	}{}
	event.Comment.ID = 99
	event.Comment.Body = body
	event.Comment.AuthorAssociation = association
	event.Comment.User.Login = commenter
	return event
}

// commenter is who commentEvent's comments are from: someone who can write,
// unless the test gave them another permission.
const commenter = "commenter"

// command applies a comment command with the executor.
func (w *world) command(e *executor.Executor, event executor.CommentEvent, workflow string) error {
	if _, given := w.gh.Permissions[commenter]; !given {
		w.gh.Permissions[commenter] = "write"
	}
	return e.ApplyCommentCommand(context.Background(), event, w.config.CommandAssociations, workflow)
}

func TestAQueueCommandBecomesItsLabelAndDispatchesAReconcile(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"})
	err := w.command(w.executor(false), commentEvent(7, "/queue hotfix", "OWNER"), "merge-queue.yml")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST /repos/o/r/issues/7/labels",
		"POST /repos/o/r/issues/comments/99/reactions",
		"POST /repos/o/r/actions/workflows/merge-queue.yml/dispatches",
	}
	if got := w.gh.Writes(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v", got)
	}
	if !slices.Equal(w.gh.PullRequests[7].Labels, []string{"ready-to-merge:hotfix"}) ||
		!slices.Equal(w.gh.Dispatches, []string{"merge-queue.yml@main"}) {
		t.Fatalf("labels = %v, dispatches = %v", w.gh.PullRequests[7].Labels, w.gh.Dispatches)
	}
}

// The event's labels are those of when the comment was made: here a /queue
// just before added the queue label after it. The dequeue removes it all
// the same, and dispatches because the pull request carried it.
func TestDequeueRemovesTheQueueLabelsTheEventDidNotSeeAndDispatches(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"}, "ready-to-merge", "bug")
	event := commentEvent(7, "/queue dequeue", "MEMBER")
	if err := w.command(w.executor(false), event, "q.yml"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.gh.PullRequests[7].Labels, []string{"bug"}) {
		t.Fatalf("labels = %v", w.gh.PullRequests[7].Labels)
	}
	if got := w.gh.Writes(); !slices.Contains(got, "DELETE /repos/o/r/issues/7/labels/ready-to-merge") ||
		!slices.Equal(w.gh.Reactions, []string{"99:+1"}) || !slices.Equal(w.gh.Dispatches, []string{"q.yml@main"}) {
		t.Fatalf("writes = %v, reactions = %v, dispatches = %v", got, w.gh.Reactions, w.gh.Dispatches)
	}
}

// /queue priority high just after /queue priority low: the event has not
// seen priority:low, which the pull request carries by now.
func TestAPriorityChangeRemovesTheLevelTheEventDidNotSee(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[priority]\nlevels = { high = 10, low = -10 }\n")
	w.openPullRequest(2, file("b.txt"), "ready-to-merge", "priority:low")
	err := w.command(w.executor(false), commentEvent(2, "/queue priority high", "OWNER"), "q.yml")
	if err != nil {
		t.Fatal(err)
	}
	if labels := w.gh.PullRequests[2].Labels; !slices.Equal(labels, []string{"ready-to-merge", "priority:high"}) {
		t.Fatalf("labels = %v", labels)
	}
}

func TestACommandThatChangesNoLabelDispatchesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"})
	for _, body := range []string{"/queue dequeue", "/queue status"} {
		if err := w.command(w.executor(false), commentEvent(7, body, "OWNER"), "q.yml"); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.gh.Dispatches) != 0 || len(w.gh.Reactions) != 2 {
		t.Fatalf("dispatches = %v, reactions = %v", w.gh.Dispatches, w.gh.Reactions)
	}
}

func TestStatusRewritesTheCommentFromTheSavedStateWithoutSavingIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"}, "ready-to-merge")
	w.config.ConcurrentBatches = 1
	state := domain.NewState()
	state.Entries[7] = &domain.Entry{PullRequest: 7, QueuedHead: domain.CommitSHA(w.gh.PullRequests[7].Head), QueuedAt: "2026-01-01T00:00:00+00:00"}
	ctx := w.executor(false)
	memory := statestore.NewMemory(state)
	ctx.Store = memory
	saved := string(memory.Data)
	if err := w.command(ctx, commentEvent(7, "/queue status", "OWNER"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	w.expectComment(7, "Queued, position 1 of 1")
	if string(memory.Data) != saved || memory.Version != 1 {
		t.Fatal("/queue status saved the state")
	}
}

// A dry run of /queue status reads what the comment would say and writes
// neither it nor the commit status.
func TestADryRunOfStatusWritesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"}, "ready-to-merge")
	state := domain.NewState()
	state.Entries[7] = &domain.Entry{PullRequest: 7, QueuedHead: domain.CommitSHA(w.gh.PullRequests[7].Head), QueuedAt: "2026-01-01T00:00:00+00:00"}
	dryRun := w.executor(true)
	dryRun.Store = statestore.NewMemory(state)
	before := len(w.gh.Writes())
	if err := w.command(dryRun, commentEvent(7, "/queue status", "OWNER"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	if writes := w.gh.Writes()[before:]; len(writes) != 0 {
		t.Fatalf("a dry run wrote: %v", writes)
	}
}

// A dry run of a command that changes labels changes none, acknowledges
// nothing and dispatches nothing.
func TestADryRunOfALabelCommandWritesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"}, "ready-to-merge")
	before := len(w.gh.Writes())
	for _, body := range []string{"/queue hotfix", "/queue dequeue"} {
		if err := w.command(w.executor(true), commentEvent(7, body, "OWNER"), "q.yml"); err != nil {
			t.Fatal(err)
		}
	}
	if writes := w.gh.Writes()[before:]; len(writes) != 0 {
		t.Fatalf("a dry run wrote: %v", writes)
	}
	if labels := w.gh.PullRequests[7].Labels; !slices.Equal(labels, []string{"ready-to-merge"}) {
		t.Fatalf("labels = %v", labels)
	}
}

// Only a comment being made is a command: an old /queue comment edited or
// deleted, in a workflow that runs for those too, is not applied again.
func TestAnEditedOrDeletedCommandCommentIsNotApplied(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"})
	for _, action := range []string{"edited", "deleted"} {
		event := commentEvent(7, "/queue", "OWNER")
		event.Action = action
		if err := w.command(w.executor(false), event, "q.yml"); err != nil {
			t.Fatal(err)
		}
	}
	if writes := w.gh.Writes(); len(writes) != 0 {
		t.Fatalf("writes = %v", writes)
	}
}

func TestAnUnauthorisedCommandChangesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"})
	if err := w.command(w.executor(false), commentEvent(7, "/queue", "NONE"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	if writes := w.gh.Writes(); len(writes) != 0 {
		t.Fatalf("writes = %v", writes)
	}
}

// An unknown command is answered with a comment, so it is answered only for
// an author who may command: anyone can comment on a public repository.
func TestAnUnknownCommandFromAnUnauthorisedAuthorIsNotAnswered(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"})
	if err := w.command(w.executor(false), commentEvent(7, "/queue launch", "NONE"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	if writes := w.gh.Writes(); len(writes) != 0 {
		t.Fatalf("writes = %v", writes)
	}
}

func TestAnUnknownCommandIsAnsweredWithWhatIsKnown(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(7, map[string]string{"a.txt": "a\n"})
	if err := w.command(w.executor(false), commentEvent(7, "/queue launch", "OWNER"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	comments := w.gh.CommentsOn(7)
	if len(comments) != 1 || !strings.Contains(comments[0], "Unknown queue command `launch`") {
		t.Fatalf("comments = %v", comments)
	}
}

// The whole path once: a labelled pull request is batched, its batch's pull
// request is opened, its checks pass, and the base fast-forwards to it.
func TestALabelledPullRequestLandsByFastForward(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	pullRequest := w.openPullRequest(1, map[string]string{"one.txt": "one\n"}, "ready-to-merge")
	w.reconcileOK()
	batch := w.batch(0)
	if !slices.Equal(batch.Entries, []domain.PullRequestNumber{1}) || w.gh.BatchPullRequest(string(batch.Branch)) == nil {
		t.Fatalf("batch = %+v, batch pull request = %v", batch, w.gh.BatchPullRequest(string(batch.Branch)))
	}
	w.expectComment(1, "Testing in batch 1 (starting checks)")
	w.gh.Pass(string(batch.Candidate), ci)
	w.reconcileOK()
	if main := w.gh.Ref("main"); main != string(batch.Candidate) {
		t.Fatalf("main = %s, want the batch head %s", main, string(batch.Candidate))
	}
	if subjects := w.commitsOnMain(); !slices.Equal(subjects, []string{"Change 1 (#1)"}) {
		t.Fatalf("main = %v", subjects)
	}
	if pullRequest.State != "CLOSED" || len(pullRequest.Labels) != 0 {
		t.Fatalf("pull request = %+v", pullRequest)
	}
	w.expectComment(1, "landed on main as https://github.com/o/r/commit/"+string(batch.EntryCommits[1]))
	if w.gh.Ref(string(batch.Branch)) != "" || w.gh.Ref(pullRequest.HeadRef) != "" {
		t.Fatal("the batch or head branch was left behind")
	}
	if state := w.state(); len(state.Entries) != 0 || len(state.Batches) != 0 {
		t.Fatalf("state = %+v", state)
	}
	if status := w.gh.StatusOf(pullRequest.Head); status == nil || status.State != "success" {
		t.Fatalf("merge-queue status = %+v", status)
	}
}

func TestADryRunWritesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, map[string]string{"one.txt": "one\n"}, "ready-to-merge")
	before := len(w.gh.Writes())
	if failed := w.executor(true).ReconcileAndReport(context.Background(), &strings.Builder{}, nil); failed {
		t.Fatal("the dry run failed")
	}
	if writes := w.gh.Writes()[before:]; len(writes) != 0 {
		t.Fatalf("a dry run wrote: %v", writes)
	}
	if w.gh.StateFile() != "" {
		t.Fatal("a dry run saved the state")
	}
}

// /queue priority moves a pull request to a level: the queue label and the
// level's label on, any other level's label off, and the next reconcile
// serves it first.
func TestAPriorityCommandMovesAPullRequestUpTheQueue(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[priority]\nlevels = { high = 10, low = -10 }\n[capacity]\nmax_batch_size = 1\nmax_batch_size_reason = \"one at a time\"\n")
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, file("b.txt"), "priority:low")
	err := w.command(w.executor(false), commentEvent(2, "/queue priority high", "OWNER"), "merge-queue.yml")
	if err != nil {
		t.Fatal(err)
	}
	if labels := w.gh.PullRequests[2].Labels; !slices.Equal(labels, []string{"ready-to-merge", "priority:high"}) {
		t.Fatalf("labels = %v", labels)
	}
	w.reconcileOK()
	if state := w.state(); len(state.Batches) == 0 || !slices.Equal(state.Batches[0].Entries, []domain.PullRequestNumber{2}) {
		t.Fatalf("batches = %+v", state.Batches)
	}
	err = w.command(w.executor(false), commentEvent(1, "/queue priority urgent", "OWNER"), "merge-queue.yml")
	if err != nil {
		t.Fatal(err)
	}
	if reply := w.gh.Comments[len(w.gh.Comments)-1].Body; !strings.Contains(reply, "high, low, none") {
		t.Fatalf("reply = %q", reply)
	}
}

// A bare /queue priority names no level: it is answered with the levels and
// changes no label, least of all the hotfix label.
func TestAPriorityCommandWithoutALevelOnlyReplies(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[priority]\nlevels = { high = 10 }\n[queue]\nhotfix_preempts = true\n")
	w.openPullRequest(1, file("a.txt"))
	if err := w.command(w.executor(false), commentEvent(1, "/queue priority", "OWNER"), "merge-queue.yml"); err != nil {
		t.Fatal(err)
	}
	if labels := w.gh.PullRequests[1].Labels; len(labels) != 0 {
		t.Fatalf("labels = %v", labels)
	}
	if reply := w.gh.Comments[len(w.gh.Comments)-1].Body; !strings.Contains(reply, "needs a level") ||
		!strings.Contains(reply, "high, none") {
		t.Fatalf("reply = %q", reply)
	}
}

// Labels are matched as GitHub matches them, without regard to case: a level
// named in any case adds its label as configured, and another level's label
// carried in another case is removed.
func TestAPriorityCommandMatchesLevelsAndLabelsWithoutRegardToCase(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[priority]\nlevels = { P0 = 10, low = -10 }\n")
	w.openPullRequest(1, file("a.txt"), "Priority:LOW")
	err := w.command(w.executor(false), commentEvent(1, "/queue priority p0", "OWNER"), "merge-queue.yml")
	if err != nil {
		t.Fatal(err)
	}
	if labels := w.gh.PullRequests[1].Labels; !slices.Equal(labels, []string{"ready-to-merge", "priority:P0"}) {
		t.Fatalf("labels = %v", labels)
	}
}

// /queue freeze on an issue freezes the queue: batches still test, nothing
// lands, and the status comments say why; /queue unfreeze there lands what
// passed meanwhile.
func TestFreezingAnIssueStopsLandingUntilItIsUnfrozen(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.gh.AddIssue(50, "Release 2.0 in progress")
	freeze := commentEvent(50, "/queue freeze for the release", "OWNER")
	freeze.Issue.PullRequest = nil
	if err := w.command(w.executor(false), freeze, "merge-queue.yml"); err != nil {
		t.Fatal(err)
	}
	if labels := w.gh.PullRequests[50].Labels; !slices.Equal(labels, []string{"merge-queue:freeze"}) {
		t.Fatalf("labels = %v", labels)
	}
	w.openPullRequest(1, file("a.txt"), label)
	for range 3 {
		w.reconcileOK()
		w.ci()
	}
	w.reconcileOK()
	if landed := w.landed(); len(landed) != 0 {
		t.Fatalf("landed %v while frozen", landed)
	}
	if !strings.Contains(w.output, "does not land: the queue is frozen by #50") {
		t.Fatalf("reconcile:\n%s", w.output)
	}
	w.expectComment(1, "The queue is frozen by #50 (Release 2.0 in progress)")
	unfreeze := commentEvent(50, "/queue unfreeze", "OWNER")
	unfreeze.Issue.PullRequest = nil
	if err := w.command(w.executor(false), unfreeze, "merge-queue.yml"); err != nil {
		t.Fatal(err)
	}
	w.settle(2)
	if landed := w.landed(); !slices.Equal(landed, []int{1}) {
		t.Fatalf("landed %v once unfrozen", landed)
	}
	enqueue := commentEvent(50, "/queue", "OWNER")
	enqueue.Issue.PullRequest = nil
	if err := w.command(w.executor(false), enqueue, "merge-queue.yml"); err != nil || len(w.gh.PullRequests[50].Labels) != 0 {
		t.Fatalf("/queue on an issue: %v, labels %v", err, w.gh.PullRequests[50].Labels)
	}
}

// [notify] tells each destination, once per reconcile and after the state is
// saved, what landed and when the queue froze and unfroze; a destination
// that refuses is a warning, not a failed reconcile.
func TestNotificationsFollowTheQueue(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	var mu sync.Mutex
	var messages []string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		messages = append(messages, string(body))
		mu.Unlock()
	}))
	t.Cleanup(server.Close)
	refusing := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusGone) }))
	t.Cleanup(refusing.Close)
	w.notifier = notify.Notifier{Repository: "o/r", Destinations: []notify.Destination{
		{Kind: notify.Ntfy, Variable: "NTFY", URL: server.URL},
		{Kind: notify.Slack, Variable: "SLACK", URL: refusing.URL},
	}}
	sent := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(messages) }
	w.gh.AddIssue(50, "Release")
	w.gh.PullRequests[50].Labels = []string{"merge-queue:freeze"}
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	if got := sent(); len(got) != 1 || got[0] != "- froze the queue for #50 (Release): it lands nothing until each is unfrozen or closed" {
		t.Fatalf("sent %q", got)
	}
	if !strings.Contains(w.output, "Warning: [notify] slack: sending to SLACK: 410 Gone") {
		t.Fatalf("reconcile:\n%s", w.output)
	}
	w.ci()
	w.reconcileOK()
	if got := sent(); len(got) != 1 {
		t.Fatalf("sent %q while nothing worth telling happened", got)
	}
	w.gh.PullRequests[50].Labels = nil
	w.settle(2)
	got := sent()
	if len(got) != 2 || !strings.Contains(got[1], "- landed batch 1") || !strings.Contains(got[1], "- unfroze the queue") {
		t.Fatalf("sent %q", got)
	}
}
