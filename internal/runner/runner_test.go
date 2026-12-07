package runner_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/runner"
	"github.com/kensac/merge-queue/internal/store"
)

func commentEvent(number int, body string, association string, labels ...string) runner.CommentEvent {
	var event runner.CommentEvent
	event.Issue.Number = number
	event.Issue.PullRequest = &struct {
		URL string `json:"url"`
	}{}
	for _, label := range labels {
		event.Issue.Labels = append(event.Issue.Labels, struct {
			Name string `json:"name"`
		}{label})
	}
	event.Comment.ID = 99
	event.Comment.Body = body
	event.Comment.AuthorAssociation = association
	return event
}

func TestAQueueCommandBecomesItsLabelAndDispatchesAReconcile(t *testing.T) {
	w := newWorld(t, "")
	w.pr(7, map[string]string{"a.txt": "a\n"})
	err := runner.HandleCommand(context.Background(), w.context(false), commentEvent(7, "/queue hotfix", "OWNER"),
		"merge-queue.yml")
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
	if !slices.Equal(w.gh.PRs[7].Labels, []string{"ready-to-merge:hotfix"}) ||
		!slices.Equal(w.gh.Dispatches, []string{"merge-queue.yml@main"}) {
		t.Fatalf("labels = %v, dispatches = %v", w.gh.PRs[7].Labels, w.gh.Dispatches)
	}
}

func TestDequeueRemovesOnlyTheLabelsPresentAndDispatches(t *testing.T) {
	w := newWorld(t, "")
	w.pr(7, map[string]string{"a.txt": "a\n"}, "ready-to-merge", "bug")
	event := commentEvent(7, "/queue dequeue", "MEMBER", "ready-to-merge", "bug")
	if err := runner.HandleCommand(context.Background(), w.context(false), event, "q.yml"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DELETE /repos/o/r/issues/7/labels/ready-to-merge",
		"POST /repos/o/r/issues/comments/99/reactions",
		"POST /repos/o/r/actions/workflows/q.yml/dispatches",
	}
	if got := w.gh.Writes(); !slices.Equal(got, want) {
		t.Fatalf("writes = %v", got)
	}
	if !slices.Equal(w.gh.PRs[7].Labels, []string{"bug"}) {
		t.Fatalf("labels = %v", w.gh.PRs[7].Labels)
	}
}

func TestACommandThatChangesNoLabelDispatchesNothing(t *testing.T) {
	w := newWorld(t, "")
	w.pr(7, map[string]string{"a.txt": "a\n"})
	for _, body := range []string{"/queue dequeue", "/queue status"} {
		if err := runner.HandleCommand(context.Background(), w.context(false), commentEvent(7, body, "OWNER"), "q.yml"); err != nil {
			t.Fatal(err)
		}
	}
	if len(w.gh.Dispatches) != 0 || len(w.gh.Reactions) != 2 {
		t.Fatalf("dispatches = %v, reactions = %v", w.gh.Dispatches, w.gh.Reactions)
	}
}

func TestStatusRewritesTheCommentFromTheSavedStateWithoutSavingIt(t *testing.T) {
	w := newWorld(t, "")
	w.pr(7, map[string]string{"a.txt": "a\n"}, "ready-to-merge")
	w.config.ConcurrentBatches = 1
	state := model.NewState()
	state.Entries[7] = &model.Entry{PR: 7, Head: w.gh.PRs[7].Head, EnqueuedAt: "2026-01-01T00:00:00+00:00"}
	ctx := w.context(false)
	memory := store.NewMemory(state)
	ctx.Store = memory
	saved := string(memory.Data)
	if err := runner.HandleCommand(context.Background(), ctx, commentEvent(7, "/queue status", "OWNER"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	w.expectComment(7, "Queued, position 1 of 1")
	if string(memory.Data) != saved || memory.Version != 1 {
		t.Fatal("/queue status saved the state")
	}
}

func TestAnUnauthorisedCommandChangesNothing(t *testing.T) {
	w := newWorld(t, "")
	w.pr(7, map[string]string{"a.txt": "a\n"})
	if err := runner.HandleCommand(context.Background(), w.context(false), commentEvent(7, "/queue", "NONE"), "q.yml"); err != nil {
		t.Fatal(err)
	}
	if writes := w.gh.Writes(); len(writes) != 0 {
		t.Fatalf("writes = %v", writes)
	}
}

func TestAnUnknownCommandIsAnsweredWithWhatIsKnown(t *testing.T) {
	w := newWorld(t, "")
	w.pr(7, map[string]string{"a.txt": "a\n"})
	if err := runner.HandleCommand(context.Background(), w.context(false), commentEvent(7, "/queue launch", "OWNER"), "q.yml"); err != nil {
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
	w := newWorld(t, "")
	pr := w.pr(1, map[string]string{"one.txt": "one\n"}, "ready-to-merge")
	w.run()
	batch := w.batch(0)
	if !slices.Equal(batch.PRs, []int{1}) || w.gh.BatchPR(batch.Branch) == nil {
		t.Fatalf("batch = %+v, batch pull request = %v", batch, w.gh.BatchPR(batch.Branch))
	}
	w.expectComment(1, "Testing in batch 1 (starting checks)")
	w.gh.Pass(batch.Head, ci)
	w.run()
	if main := w.gh.Ref("main"); main != batch.Head {
		t.Fatalf("main = %s, want the batch head %s", main, batch.Head)
	}
	if subjects := w.commitsOnMain(); !slices.Equal(subjects, []string{"Change 1 (#1)"}) {
		t.Fatalf("main = %v", subjects)
	}
	if pr.State != "CLOSED" || len(pr.Labels) != 0 {
		t.Fatalf("pull request = %+v", pr)
	}
	w.expectComment(1, "landed on main as https://github.com/o/r/commit/"+batch.Commits[1])
	if w.gh.Ref(batch.Branch) != "" || w.gh.Ref(pr.HeadRef) != "" {
		t.Fatal("the batch or head branch was left behind")
	}
	if state := w.state(); len(state.Entries) != 0 || len(state.Batches) != 0 {
		t.Fatalf("state = %+v", state)
	}
	if status := w.gh.StatusOf(pr.Head); status == nil || status.State != "success" {
		t.Fatalf("merge-queue status = %+v", status)
	}
}

func TestADryRunWritesNothing(t *testing.T) {
	w := newWorld(t, "")
	w.pr(1, map[string]string{"one.txt": "one\n"}, "ready-to-merge")
	before := len(w.gh.Writes())
	if failed := runner.RunOnce(context.Background(), w.context(true), &strings.Builder{}, nil); failed {
		t.Fatal("the dry run failed")
	}
	if writes := w.gh.Writes()[before:]; len(writes) != 0 {
		t.Fatalf("a dry run wrote: %v", writes)
	}
	if w.gh.StateFile() != "" {
		t.Fatal("a dry run saved the state")
	}
}
