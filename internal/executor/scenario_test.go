package executor_test

// Scenarios: the real executor and adapters against the fake GitHub and
// real git, one story each. Every reconcile is followed by the invariants in harness_test.go.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/statestore"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

const label = "ready-to-merge"

func file(name string) map[string]string { return map[string]string{name: name + "\n"} }

func TestPullRequestsQueuedTogetherLandTogetherAsOneCommitEach(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	for n := 1; n <= 3; n++ {
		w.openPullRequest(n, file(fmt.Sprintf("f%d.txt", n)), label)
	}
	if rounds := w.settle(5); rounds != 2 {
		t.Fatalf("took %d rounds, want 2 (build, then land)", rounds)
	}
	if got := w.landed(); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("landed = %v", got)
	}
	if len(w.gh.Landings) != 1 {
		t.Fatalf("the base moved %d times, want once for the one batch", len(w.gh.Landings))
	}
	for n := 1; n <= 3; n++ {
		if w.gh.PullRequests[n].State != "CLOSED" {
			t.Fatalf("#%d is %s", n, w.gh.PullRequests[n].State)
		}
		w.expectComment(n, "landed on main")
	}
}

// #3 of 4 breaks CI. The batch of four fails, is retested in halves, and
// the half with #3 in halves again, until #3 fails alone and is removed with
// the failing check linked. The rest land.
func TestAFailingPullRequestIsFoundByBisectionAndTheRestLand(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	for n := 1; n <= 4; n++ {
		content := file(fmt.Sprintf("f%d.txt", n))
		if n == 3 {
			content = map[string]string{"f3.txt": Broken}
		}
		w.openPullRequest(n, content, label)
	}
	w.settle(10)
	if got := w.landed(); !slices.Equal(got, []int{1, 2, 4}) {
		t.Fatalf("landed = %v", got)
	}
	w.expectComment(3, "removed from the queue: "+string(domain.EvictedFailedAlone)+" (failed: [check](https://github.com/o/r/actions/runs/")
	if labels := w.gh.PullRequests[3].Labels; len(labels) != 0 {
		t.Fatalf("#3 kept its labels: %v", labels)
	}
	if status := w.gh.StatusOf(w.gh.PullRequests[3].Head); status == nil || status.State != "failure" {
		t.Fatalf("#3's merge-queue status = %+v", status)
	}
}

func TestAPullRequestLeavesTheQueueWithItsReason(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		act    func(w *world, pullRequest *fakegithub.PullRequest)
		reason domain.DepartureReason
		// keepsLabel: the queue leaves the labels alone (a person removed
		// them, or the pull request is closed).
		keepsLabel bool
	}{
		"closed":     {func(_ *world, pullRequest *fakegithub.PullRequest) { pullRequest.State = "CLOSED" }, domain.WithdrawnClosed, true},
		"unlabelled": {func(_ *world, pullRequest *fakegithub.PullRequest) { pullRequest.Labels = nil }, domain.WithdrawnUnlabelled, true},
		"pushed": {func(w *world, pullRequest *fakegithub.PullRequest) {
			pullRequest.Head = w.remote.PullRequest(pullRequest.Number, pullRequest.Head, file("more.txt"))
			w.gh.Pass(pullRequest.Head, ci)
		}, domain.WithdrawnNewPush, false},
		"draft":      {func(_ *world, pullRequest *fakegithub.PullRequest) { pullRequest.Draft = true }, domain.WithdrawnDraft, false},
		"retargeted": {func(_ *world, pullRequest *fakegithub.PullRequest) { pullRequest.Base = "release" }, domain.WithdrawnRetargeted, false},
		"red":        {func(w *world, pullRequest *fakegithub.PullRequest) { w.gh.SetCheck(pullRequest.Head, ci, "failure") }, domain.EvictedOwnChecksFailed, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, "")
			pullRequest := w.openPullRequest(1, file("a.txt"), label)
			w.reconcileOK()
			if w.state().Entries[1] == nil {
				t.Fatal("#1 was not queued")
			}
			tc.act(w, pullRequest)
			w.reconcileOK()
			w.invariants()
			if w.state().Entries[1] != nil || len(w.state().Batches) != 0 {
				t.Fatalf("#1 is still queued: %+v", w.state())
			}
			w.expectComment(1, "removed from the queue: "+tc.reason.Text())
			if hasLabel := slices.Contains(pullRequest.Labels, label); hasLabel && !tc.keepsLabel {
				t.Fatal("the queue label was left on a pull request the queue removed")
			}
			if w.gh.Ref("merge-queue/batch-1") != "" {
				t.Fatal("the batch the pull request left was not deleted")
			}
		})
	}
}

func TestPullRequestsTheBatchCannotHoldAreRemovedAndTheRestLand(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, map[string]string{"shared.txt": "one\n"}, label)
	w.openPullRequest(2, map[string]string{"shared.txt": "two\n"}, label)
	w.openPullRequest(3, map[string]string{".github/workflows/x.yml": "on: push\n"}, label)
	w.openPullRequest(4, file("d.txt"), label)
	w.settle(5)
	if got := w.landed(); !slices.Equal(got, []int{1, 4}) {
		t.Fatalf("landed = %v", got)
	}
	w.expectComment(2, "removed from the queue: "+string(domain.EvictedConflict)+
		" (conflicts with pull requests ahead of it in this batch in shared.txt)")
	w.expectComment(3, "removed from the queue: "+string(domain.EvictedWorkflowChange)+" (.github/workflows/x.yml)")
}

func TestAPullRequestWithFailingOwnChecksIsRefusedEntry(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	pullRequest := w.openPullRequest(1, file("a.txt"))
	w.gh.SetCheck(pullRequest.Head, ci, "failure")
	pullRequest.Labels = []string{label}
	w.reconcileOK()
	w.expectComment(1, "removed from the queue: "+string(domain.EvictedOwnChecksFailed))
	if len(pullRequest.Labels) != 0 || len(w.state().Entries) != 0 {
		t.Fatalf("labels = %v, state = %+v", pullRequest.Labels, w.state())
	}
}

func TestAPullRequestWaitsForItsOwnChecksBeforeJoiningABatch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	pullRequest := w.openPullRequest(1, file("a.txt"))
	w.gh.Checks[pullRequest.Head] = nil
	w.gh.SetCheck(pullRequest.Head, ci, "pending")
	pullRequest.Labels = []string{label}
	w.reconcileOK()
	if state := w.state(); state.Entries[1] == nil || len(state.Batches) != 0 {
		t.Fatalf("state = %+v", state)
	}
	w.expectComment(1, "this PR's own checks are waiting on: check")
	w.gh.Pass(pullRequest.Head, ci)
	w.settle(4)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
}

func TestTheBaseMovingOutsideTheQueueRebuildsTheBatchOnTheNewBase(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	first := w.batch(0)
	moved := w.remote.Advance(file("outside.txt"))
	w.gh.Push("main", moved)
	w.gh.Pass(string(first.Candidate), ci)
	w.reconcileOK()
	rebuilt := w.batch(0)
	if rebuilt.ID == first.ID || string(rebuilt.BatchBase) != moved {
		t.Fatalf("rebuilt = %+v, want a new batch on %s", rebuilt, moved[:7])
	}
	if w.gh.Ref(string(first.Branch)) != "" {
		t.Fatal("the stale batch's branch was not deleted")
	}
	w.settle(3)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
}

func TestACancelledAttemptIsRerunRatherThanWaitedOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	batch := w.batch(0)
	w.gh.SetCheck(string(batch.Candidate), ci, "cancelled")
	w.reconcileOK()
	w.reconcileOK()
	if len(w.gh.Reruns) != 1 {
		t.Fatalf("reruns = %v, want one rerun of the cancelled run", w.gh.Reruns)
	}
	if w.batch(0).ID != batch.ID {
		t.Fatalf("the batch was not kept while its rerun runs: %+v", w.state())
	}
	w.settle(3)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
}

func TestABatchCancelledAgainAndAgainIsRebuilt(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	first := w.batch(0)
	w.gh.SetCheck(string(first.Candidate), ci, "cancelled")
	for range domain.MaxRerunsPerBatch {
		w.reconcileOK()
		w.gh.Complete(string(first.Candidate), ci, "cancelled")
	}
	w.reconcileOK()
	if !strings.Contains(w.output, "check was cancelled") {
		t.Fatalf("the reconcile did not say why the batch was abandoned:\n%s", w.output)
	}
	if len(w.gh.Reruns) != domain.MaxRerunsPerBatch {
		t.Fatalf("reruns = %v, want %d before rebuilding", w.gh.Reruns, domain.MaxRerunsPerBatch)
	}
}

func TestACancelledCheckFromOutsideActionsAbandonsTheBatch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	first := w.batch(0)
	w.gh.SetCheck(string(first.Candidate), ci, "cancelled")
	checks := w.gh.Checks[string(first.Candidate)]
	checks[len(checks)-1].DetailsURL = "https://ci.example/build/1"
	w.reconcileOK()
	if len(w.state().Batches) > 0 && w.batch(0).ID == first.ID {
		t.Fatal("the batch is still waited on")
	}
	if !strings.Contains(w.output, "check was cancelled") {
		t.Fatalf("output:\n%s", w.output)
	}
}

// A second batch builds on the first while it is in flight, and lands right
// after it. When the first fails, the second is abandoned with it and rebuilt.
func TestABatchBuiltOnABatchInFlightLandsInOrderOrIsRebuilt(t *testing.T) {
	t.Parallel()
	t.Run("both pass", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, "")
		w.openPullRequest(1, file("a.txt"), label)
		w.reconcileOK()
		w.openPullRequest(2, file("b.txt"), label)
		w.reconcileOK()
		first, second := w.batch(0), w.batch(1)
		if string(second.BatchBase) != string(first.Candidate) {
			t.Fatalf("the second batch is on %s, not the first batch's head", string(second.BatchBase)[:7])
		}
		w.ci()
		w.reconcileOK()
		if got := w.landed(); !slices.Equal(got, []int{1, 2}) {
			t.Fatalf("landed = %v", got)
		}
		if !slices.Equal(w.gh.Landings, []string{string(first.Candidate), string(second.Candidate)}) {
			t.Fatal("the batches did not land in order")
		}
	})
	t.Run("the first fails", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t, "")
		w.openPullRequest(1, map[string]string{"a.txt": Broken}, label)
		w.reconcileOK()
		w.openPullRequest(2, file("b.txt"), label)
		w.reconcileOK()
		second := w.batch(1)
		w.ci()
		w.reconcileOK()
		if state := w.state(); state.Entries[1] != nil || state.BatchHolding(2) == nil || state.BatchHolding(2).ID == second.ID {
			t.Fatalf("state = %+v", state)
		}
		w.settle(4)
		if got := w.landed(); !slices.Equal(got, []int{2}) {
			t.Fatalf("landed = %v", got)
		}
	})
}

func TestTheHotfixLabelGoesFirst(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[capacity]\nmax_batch_size = 1\nmax_batch_size_reason = \"one at a time, to see the order\"\n"+
		"concurrent_batches = 1\nconcurrent_batches_reason = \"the same\"\n")
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, file("b.txt"), label)
	w.openPullRequest(3, file("c.txt"), "ready-to-merge:hotfix")
	w.settle(10)
	if got := w.landed(); !slices.Equal(got, []int{3, 1, 2}) {
		t.Fatalf("landed = %v", got)
	}
}

// GitHub matches label names without regard to case, so a pull request
// labelled in other capitals is queued, and the queue takes that label off
// when it lands or is evicted.
func TestTheQueueLabelIsMatchedAndRemovedWithoutRegardToCase(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	landing := w.openPullRequest(1, file("a.txt"), "Ready-To-Merge")
	evicted := w.openPullRequest(2, file("b.txt"), "READY-TO-MERGE")
	w.reconcileOK()
	if w.state().Entries[1] == nil || w.state().Entries[2] == nil {
		t.Fatalf("not both queued: %+v", w.state().Entries)
	}
	w.gh.SetCheck(evicted.Head, ci, "failure")
	w.settle(5)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
	w.expectComment(2, "removed from the queue: "+domain.EvictedOwnChecksFailed.Text())
	for _, pullRequest := range []*fakegithub.PullRequest{landing, evicted} {
		if len(pullRequest.Labels) != 0 {
			t.Fatalf("#%d kept its labels: %v", pullRequest.Number, pullRequest.Labels)
		}
	}
}

func TestQueuedPullRequestsHaveAutoMergeTurnedOff(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	pullRequest := w.openPullRequest(1, file("a.txt"), label)
	pullRequest.AutoMerge = true
	w.reconcileOK()
	if pullRequest.AutoMerge {
		t.Fatal("auto-merge is still on for a queued pull request")
	}
}

func TestAHeadBranchIsDeletedUnlessAnotherPullRequestTargetsItOrItIsAFork(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	own := w.openPullRequest(1, file("a.txt"), label)
	fork := w.openPullRequest(2, file("b.txt"), label)
	fork.HeadRepo = "someone/r"
	stacked := w.openPullRequest(3, file("c.txt"), label)
	w.gh.AddPullRequest(&fakegithub.PullRequest{Number: 4, Head: stacked.Head, Base: stacked.HeadRef, HeadRef: "on-top"})
	w.settle(4)
	if w.gh.Ref(own.HeadRef) != "" {
		t.Fatal("the landed pull request's branch was kept")
	}
	if w.gh.Ref(stacked.HeadRef) == "" || w.gh.PullRequests[4].State != "OPEN" {
		t.Fatal("deleting a branch another pull request targets closed that pull request")
	}
	if landed := w.landed(); !slices.Contains(landed, fork.Number) {
		t.Fatalf("landed = %v, want the fork's pull request among them", landed)
	}
	if w.gh.Ref(fork.HeadRef) == "" {
		t.Fatal("the queue deleted a branch of this repository named like a fork's head branch")
	}
}

func TestWorkflowsThatMustRunAfterALandingAreDispatched(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.config.AfterLandingWorkflows = []string{"build.yml"}
	w.openPullRequest(1, file("a.txt"), label)
	w.settle(3)
	if !slices.Equal(w.gh.Dispatches, []string{"build.yml@main"}) {
		t.Fatalf("dispatches = %v", w.gh.Dispatches)
	}
}

func TestWithoutAPullRequestTokenTheReconcileSaysWhoMustOpenTheBatchPullRequest(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	ctx := w.executor(false)
	ctx.CanOpenPullRequests = false
	var out strings.Builder
	if failed := ctx.ReconcileAndReport(context.Background(), &out, &out); failed {
		t.Fatal(out.String())
	}
	if !strings.Contains(out.String(), "Waiting: merge-queue/batch-1 needs a batch pull request into the base") ||
		w.gh.BatchPullRequest("merge-queue/batch-1") != nil {
		t.Fatalf("output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "## Merge queue") {
		t.Fatalf("no job summary:\n%s", out.String())
	}
	// The log and the summary both say how, to someone who has only them.
	byHand := "`gh pr create --base main --head merge-queue/batch-1 --fill`"
	if strings.Count(out.String(), byHand) != 2 {
		t.Fatalf("the output does not say twice how to open the batch pull request:\n%s", out.String())
	}
}

func TestABatchBuildThatFailsKeepsItsPullRequestsQueuedAndSaysSo(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	ctx := w.executor(false)
	ctx.Git.(*gitrepo.Repository).Remote = "nowhere"
	var out strings.Builder
	if failed := ctx.ReconcileAndReport(context.Background(), &out, nil); !failed {
		t.Fatal("a reconcile whose batch could not be built did not fail")
	}
	if !strings.Contains(out.String(), "Error: batch 1:") || w.state().Entries[1] == nil {
		t.Fatalf("output:\n%s\nstate = %+v", out.String(), w.state())
	}
	w.settle(3)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
}

func TestAReconcileThatLostTheStateRaceLeavesItToTheNext(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	w.openPullRequest(2, file("b.txt"), label)
	// Another reconcile writes the state while this one is part way through.
	raced := false
	w.gh.OnWrite = func(call fakegithub.Call) {
		if raced || !strings.Contains(call.Path, "/statuses/") {
			return
		}
		raced = true
		other := &statestore.Branch{API: w.api("someone"), Branch: w.config.StateBranch, Path: w.config.StatePath}
		state, version, err := other.Load(context.Background())
		if err == nil {
			_, err = other.Save(context.Background(), state, version, "another reconcile")
		}
		if err != nil {
			t.Error(err)
		}
	}
	if failed := w.reconcile(); failed || !raced {
		t.Fatalf("failed = %v, raced = %v:\n%s", failed, raced, w.output)
	}
	w.gh.OnWrite = nil
	w.ci()
	w.settle(4)
	if got := w.landed(); !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("landed = %v", got)
	}
}

// A state branch made by hand before the first reconcile holds no state
// file: the first reconcile writes it there, and the queue goes on from it.
func TestAStateBranchWithoutTheStateFileGetsOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	testutil.Git(t, w.remote.Bare, "update-ref", "refs/heads/"+string(w.config.StateBranch), w.remote.Base)
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	if w.state().Entries[1] == nil {
		t.Fatalf("the reconcile saved no state:\n%s", w.output)
	}
	w.settle(3)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
}

// A reconcile can stop after any write, or lose GitHub's answer to it after
// GitHub applied it. Whichever write it was, the next reconciles finish the
// work: everything lands once, and nothing is duplicated (invariants checks
// that no pull request has two status comments).
func TestTheQueueRecoversFromAReconcileStoppingAfterAnyWrite(t *testing.T) {
	t.Parallel()
	skipSweepIfShort(t)
	recoversFromStoppingAfterAnyWrite(t, domain.SquashLanding)
}

// Under the merge landing GitHub marks a pull request merged the moment the
// base holds its head, before the queue has recorded the landing: a
// reconcile that stopped there must not take the merged pull request for
// one a person closed.
func TestUnderTheMergeLandingTheQueueRecoversFromAReconcileStoppingAfterAnyWrite(t *testing.T) {
	t.Parallel()
	skipSweepIfShort(t)
	recoversFromStoppingAfterAnyWrite(t, domain.MergeLanding)
}

// recoversFromStoppingAfterAnyWrite sweeps the reconcile that does the most:
// it lands batch 1 (moves the base, tells its pull requests, closes them,
// deletes their branches and the batch's) and forms batch 2.
func recoversFromStoppingAfterAnyWrite(t *testing.T, landing domain.LandingStyle) {
	toml := "[queue]\nlanding = \"" + string(landing) + "\"\n"
	scenario := func(w *world) {
		w.openPullRequest(1, file("a.txt"), label)
		w.openPullRequest(2, file("b.txt"), label)
		w.reconcileOK()
		w.openPullRequest(3, file("c.txt"), label)
		w.ci()
	}
	// The reference: the writes the next reconcile makes when nothing fails.
	reference := newWorld(t, toml)
	scenario(reference)
	before := len(reference.gh.Writes())
	reference.reconcileOK()
	made := reference.gh.Writes()[before:]
	writes := len(made)
	if !slices.Contains(made, "PATCH /repos/"+fakegithub.Repository+"/git/refs/heads/main") || len(reference.state().Batches) != 1 {
		t.Fatalf("the reference reconcile did not land batch 1 and form batch 2: it wrote %v", made)
	}
	faults := map[string]func(k int) func(fakegithub.Call, int) fakegithub.Failure{
		"stops after write %d":         stopAfterWrite,
		"loses the answer to write %d": loseTheAnswerToWrite,
	}
	for name, fault := range faults {
		for k := range writes {
			t.Run(fmt.Sprintf(name, k), func(t *testing.T) {
				t.Parallel()
				w := newWorld(t, toml)
				scenario(w)
				w.gh.Fault = fault(k)
				w.reconcile()
				w.gh.Fault = nil
				w.invariants()
				w.settle(6)
				if got := w.landed(); !slices.Equal(got, []int{1, 2, 3}) {
					t.Fatalf("landed = %v", got)
				}
				if branches := w.batchBranches(); len(branches) != 0 {
					t.Fatalf("batch branches left behind: %v", branches)
				}
				for _, number := range []int{1, 2, 3} {
					if comment := w.gh.Comment(number); strings.Contains(comment, "removed from the queue") {
						t.Fatalf("#%d landed, and its status comment says it was removed:\n%s", number, comment)
					}
					if state := w.gh.PullRequests[number].State; state == "OPEN" {
						t.Fatalf("#%d landed and is still open", number)
					}
				}
			})
		}
	}
}

// A reconcile stopped before writing the state can leave a batch's branch
// with its pull request open. The next one builds that batch under another
// number: a push over the branch, made with the workflow token, would put
// commits on an open pull request whose checks GitHub then holds until
// someone approves them, and the batch would wait for checks that never run.
func TestABatchLeftByAStoppedReconcileIsRebuiltUnderAnotherNumber(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.reconcileOK()
	w.openPullRequest(1, file("a.txt"), label)
	w.gh.Fault = func(call fakegithub.Call, _ int) fakegithub.Failure {
		if call.Method == http.MethodPut && strings.HasSuffix(call.Path, "/contents/state.json") {
			return fakegithub.Failure{Status: http.StatusInternalServerError}
		}
		return fakegithub.Failure{}
	}
	w.reconcile()
	w.gh.Fault = nil
	leftBranch := string(w.config.BatchBranch(1))
	left := w.batchPullRequest(leftBranch)
	if left == nil || left.State != "OPEN" || len(w.state().Batches) != 0 {
		t.Fatalf("the stopped reconcile left %+v, and the state holds %+v", left, w.state().Batches)
	}
	leftHead := left.Head

	w.reconcileOK()
	if batch := w.batch(0); batch.ID != 2 {
		t.Fatalf("rebuilt as batch %d, want 2", batch.ID)
	}
	if left.Head != leftHead || left.State == "OPEN" || slices.Contains(w.batchBranches(), leftBranch) {
		t.Fatalf("the batch left behind is %+v, was at %s; batch branches %v", left, leftHead, w.batchBranches())
	}
	if rebuilt := w.batchPullRequest(string(w.config.BatchBranch(2))); rebuilt == nil || rebuilt.State != "OPEN" {
		t.Fatalf("batch 2's pull request is %+v", rebuilt)
	}
	w.settle(3)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
}

// batchPullRequest is the pull request from a batch branch, or nil.
func (w *world) batchPullRequest(branch string) *fakegithub.PullRequest {
	for _, pullRequest := range w.gh.PullRequests {
		if pullRequest.HeadRef == branch {
			return pullRequest
		}
	}
	return nil
}

// stopAfterWrite fails every request after the k-th write, as when a
// reconcile stops there.
func stopAfterWrite(k int) func(fakegithub.Call, int) fakegithub.Failure {
	made := 0
	return func(call fakegithub.Call, _ int) fakegithub.Failure {
		if made >= k {
			return fakegithub.Failure{Status: 500}
		}
		if call.Write() {
			made++
		}
		return fakegithub.Failure{}
	}
}

// loseTheAnswerToWrite applies the k-th write and answers it 502, as when
// GitHub applied it and its answer was lost; every other request is served.
func loseTheAnswerToWrite(k int) func(fakegithub.Call, int) fakegithub.Failure {
	made := 0
	return func(call fakegithub.Call, _ int) fakegithub.Failure {
		if !call.Write() {
			return fakegithub.Failure{}
		}
		made++
		if made == k+1 {
			return fakegithub.Failure{Status: 502, Applied: true}
		}
		return fakegithub.Failure{}
	}
}

// Protection refuses a landing (a rule the queue's checks do not cover, for
// a while). The reconcile says so, does not list the landing as done, and
// keeps the batch; the next lands it.
func TestARefusedLandingIsReportedAndRetried(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	w.ci()
	w.gh.Fault = func(call fakegithub.Call, _ int) fakegithub.Failure {
		if call.Method == http.MethodPatch && call.Path == "/repos/o/r/git/refs/heads/main" {
			return fakegithub.Failure{Status: http.StatusUnprocessableEntity}
		}
		return fakegithub.Failure{}
	}
	w.reconcileOK()
	w.gh.Fault = nil
	if !strings.Contains(w.output, "Warning: landing batch 1: ") || !strings.Contains(w.output, "422") ||
		!strings.Contains(w.output, "the batch stays and the next reconcile tries again") {
		t.Fatalf("the refusal is not reported:\n%s", w.output)
	}
	if strings.Contains(w.output, "  - fast-forward the base") {
		t.Fatalf("the refused landing is listed as an action applied:\n%s", w.output)
	}
	if len(w.state().Batches) != 1 || len(w.landed()) != 0 {
		t.Fatalf("batches = %+v, landed = %v", w.state().Batches, w.landed())
	}
	w.reconcileOK()
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v:\n%s", got, w.output)
	}
}

// A person deletes a queued entry's status comment. The queue writes a new
// one when it next has something to say, and goes on landing or withdrawing.
func TestADeletedStatusCommentIsWrittenAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		act  func(w *world)
		says string
	}{
		"it lands": {func(*world) {}, "landed on main"},
		"it departs": {func(w *world) { w.gh.PullRequests[1].Labels = nil },
			"removed from the queue: " + domain.WithdrawnUnlabelled.Text()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, "")
			w.openPullRequest(1, file("a.txt"), label)
			w.openPullRequest(2, file("b.txt"), label)
			w.reconcileOK()
			comment := w.state().Entries[1].StatusComment
			if comment == nil {
				t.Fatal("#1's status comment was not recorded")
			}
			w.gh.DeleteComment(int64(*comment))
			tc.act(w)
			w.settle(4)
			w.expectComment(1, tc.says)
			if comments := w.gh.CommentsOn(1); len(comments) != 1 {
				t.Fatalf("#1 has %d comments, want its one status comment: %q", len(comments), comments)
			}
			if landed := w.landed(); !slices.Contains(landed, 2) {
				t.Fatalf("landed = %v", landed)
			}
		})
	}
}

// batchBranches lists the batch branches the remote holds. It asks git and
// not the fake's pull requests: an orphan is a branch pushed by a reconcile
// that stopped before it opened the batch pull request.
func (w *world) batchBranches() []string {
	refs := testutil.Git(w.t, w.remote.Bare, "for-each-ref", "--format=%(refname:short)", "refs/heads/"+w.config.BatchBranchPrefix+"*")
	return strings.Fields(refs)
}

// Under the merge landing each pull request lands with its own commits
// behind a merge commit, and GitHub, not the queue, marks it merged.
func TestUnderTheMergeLandingPullRequestsLandAsMerged(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[queue]\nlanding = \"merge\"\n")
	first := w.openPullRequest(1, file("a.txt"), label)
	second := w.openPullRequest(2, file("b.txt"), label)
	w.settle(4)
	if landed := w.landed(); !slices.Equal(landed, []int{1, 2}) {
		t.Fatalf("landed %v", landed)
	}
	for _, pullRequest := range []*fakegithub.PullRequest{first, second} {
		if pullRequest.State != "MERGED" {
			t.Fatalf("#%d is %s, not merged", pullRequest.Number, pullRequest.State)
		}
		if testutilOK(w.remote.Bare, "merge-base", "--is-ancestor", pullRequest.Head, "main") != nil {
			t.Fatalf("#%d's own commit is not on main", pullRequest.Number)
		}
	}
	for _, call := range w.gh.Calls {
		if call.Method == http.MethodPatch && strings.Contains(call.Body, `"closed"`) {
			t.Fatalf("the queue closed a pull request it merged: %+v", call)
		}
	}
	w.expectComment(1, "merged into main by")
}

// An expired pull request token, routine for a fine-grained token, fails the
// reconcile with what to do about it, and the batch waits for its pull
// request.
func TestARefusedPullRequestTokenSaysWhatToDo(t *testing.T) {
	t.Parallel()
	for status, says := range map[int]string{
		http.StatusUnauthorized: "it is expired, revoked or mistyped",
		http.StatusForbidden:    "it cannot open pull requests here",
	} {
		w := newWorld(t, "")
		w.gh.RefusedTokens = map[string]int{"pull-request-token": status}
		w.openPullRequest(1, file("a.txt"), label)
		if !w.reconcile() {
			t.Fatalf("the reconcile succeeded:\n%s", w.output)
		}
		if !strings.Contains(w.output, "the pull-request-token was refused: "+says) {
			t.Fatalf("status %d:\n%s", status, w.output)
		}
		w.gh.RefusedTokens = nil
		w.reconcileOK()
		w.ci()
		w.settle(3)
		if landed := w.landed(); !slices.Equal(landed, []int{1}) {
			t.Fatalf("landed %v once the token worked", landed)
		}
	}
}

// A pull request changing an isolated path is tested in a batch of its own,
// read from its changed files; the batch pull request says why.
func TestAPullRequestChangingAnIsolatedPathIsTestedAlone(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[batching]\nisolate_paths = [\"db/migrations/**\"]\n")
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, map[string]string{"db/migrations/001.sql": "create table t;\n"}, label)
	w.openPullRequest(3, file("c.txt"), label)
	w.reconcileOK()
	if !strings.Contains(w.output, "formed batch 1 on") || !strings.Contains(w.output, ": #1 (the only ready entry before #2, which is tested alone: it changes db/migrations/001.sql, which matches db/migrations/**)") {
		t.Fatalf("first batch:\n%s", w.output)
	}
	if body := w.gh.BatchPullRequest("merge-queue/batch-1").Body; !strings.Contains(body, "Why these pull requests: the only ready entry before #2") {
		t.Fatalf("batch pull request body:\n%s", body)
	}
	w.settle(8)
	if landed := w.landed(); !slices.Equal(landed, []int{1, 2, 3}) {
		t.Fatalf("landed %v", landed)
	}
}

// A stack lands in order whatever its priorities, each squashed to its own
// change even when it edits the same lines as the pull request below it. A
// pull request stacked on one that landed before it was queued keeps its
// base branch until it is queued, then is retargeted at main.
func TestAStackLandsInOrderAndOutlivesItsBaseBranch(t *testing.T) {
	t.Parallel()
	for _, landing := range []string{"squash", "merge"} {
		t.Run(landing, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, "[queue]\nlanding = \""+landing+"\"\n")
			first := w.openPullRequest(1, map[string]string{"a.txt": "one\n"}, label)
			second := w.openStackedPullRequest(2, first, map[string]string{"a.txt": "two\n"}, "ready-to-merge:hotfix")
			third := w.openStackedPullRequest(3, second, map[string]string{"a.txt": "three\n"})
			w.settle(6)
			if landed := w.landed(); !slices.Equal(landed, []int{1, 2}) {
				t.Fatalf("landed %v", landed)
			}
			// #1 and #2 landed together, and nothing targets #1's head
			// branch any more.
			if len(w.gh.Landings) != 1 || w.gh.Ref("feature-1") != "" {
				t.Fatalf("%d landings; feature-1 is at %q", len(w.gh.Landings), w.gh.Ref("feature-1"))
			}
			// #3 is not queued, so its base branch is kept for it.
			if third.State != "OPEN" || third.Base != "feature-2" || w.gh.Ref("feature-2") == "" {
				t.Fatalf("#3 is %s on %s", third.State, third.Base)
			}
			third.Labels = []string{label}
			w.settle(6)
			if landed := w.landed(); !slices.Equal(landed, []int{1, 2, 3}) {
				t.Fatalf("landed %v: %s", landed, w.gh.Comment(3))
			}
			if got := testOutput(t, w.remote.Bare, "show", "main:a.txt"); got != "three\n" {
				t.Fatalf("a.txt on main is %q", got)
			}
			if third.Base != "main" || w.gh.Ref("feature-2") != "" || w.gh.Ref("feature-3") != "" {
				t.Fatalf("#3 is on %s; the landed head branches are not all deleted", third.Base)
			}
		})
	}
}

// GitHub answers a long list a page at a time, and a status check rollup
// only up to the page asked for. With pages of two, a pull request's rollup
// is cut short and its checks are read from the commit instead, and a
// required commit status on the third page of statuses is still read, on
// its head and on its batch's candidate: the batch lands.
func TestChecksPastTheFirstPageAreRead(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.gh.PageSize = 2
	w.gh.Protection = append(w.gh.Protection, "deploy")
	report := func(sha string) {
		w.gh.Pass(sha, "lint", "docs")
		for _, context := range []string{"build/a", "build/b", "deploy"} {
			w.gh.SetStatus(sha, context, "success")
		}
	}
	report(w.openPullRequest(1, file("a.txt"), label).Head)
	w.reconcileOK()
	if len(w.state().Batches) != 1 {
		t.Fatalf("#1 was not batched: %s\n%s", w.gh.Comment(1), w.output)
	}
	w.ci()
	report(w.gh.BatchPullRequest(string(w.batch(0).Branch)).Head)
	w.reconcileOK()
	if landed := w.landed(); !slices.Equal(landed, []int{1}) {
		t.Fatalf("landed %v: %s", landed, w.gh.Comment(1))
	}
}

// A branch can have had several pull requests. The one a pull request is
// stacked on is the newest from its base branch, as GitHub lists them first,
// here #9, which landed, and not #5, closed long ago.
func TestAPullRequestIsStackedOnTheNewestPullRequestFromItsBaseBranch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	head := w.remote.PullRequest(5, w.gh.Ref("main"), file("old.txt"))
	w.gh.AddPullRequest(&fakegithub.PullRequest{Number: 5, Head: head, HeadRef: "feature-x", State: "CLOSED"})
	head = w.remote.PullRequest(9, w.gh.Ref("main"), file("x.txt"))
	w.gh.Pass(head, ci)
	current := w.gh.AddPullRequest(&fakegithub.PullRequest{Number: 9, Head: head, HeadRef: "feature-x", Labels: []string{label}})
	// A fork's branch of the same name is another branch: its newer pull
	// request is not what #10 is stacked on.
	head = w.remote.PullRequest(11, w.gh.Ref("main"), file("fork.txt"))
	w.gh.AddPullRequest(&fakegithub.PullRequest{Number: 11, Head: head, HeadRef: "feature-x", HeadRepo: "someone/r"})
	stacked := w.openStackedPullRequest(10, current, file("y.txt"))
	w.settle(6)
	stacked.Labels = []string{label}
	w.settle(6)
	if landed := w.landed(); !slices.Equal(landed, []int{9, 10}) {
		t.Fatalf("landed %v: %s", landed, w.gh.Comment(10))
	}
	if stacked.Base != "main" || w.gh.Ref("feature-x") != "" {
		t.Fatalf("#10 is on %s; feature-x is at %q", stacked.Base, w.gh.Ref("feature-x"))
	}
}

// Lanes keep batches apart: a pull request is in the lanes its changed files
// (or the lane command) put it in, and a batch only holds one lane's.
func TestLanesNeverShareABatch(t *testing.T) {
	t.Parallel()
	for name, lanes := range map[string]string{
		"paths":   "[lanes]\npaths = { web = [\"web/**\"], api = [\"api/**\"] }\n",
		"command": "[lanes]\ncommand = 'cut -d/ -f1 | grep -E \"^(web|api)$\" | sort -u'\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, lanes)
			w.openPullRequest(1, map[string]string{"web/a.txt": "a\n"}, label)
			w.openPullRequest(2, map[string]string{"api/b.txt": "b\n"}, label)
			w.openPullRequest(3, map[string]string{"web/c.txt": "c\n"}, label)
			w.reconcileOK()
			batches := w.state().Batches
			if len(batches) != 2 || !slices.Equal(batches[0].Entries, []domain.PullRequestNumber{1, 3}) ||
				!strings.Contains(batches[0].Why, "in lane web") {
				t.Fatalf("batches:\n%s", w.output)
			}
			w.settle(6)
			if landed := w.landed(); len(landed) != 3 {
				t.Fatalf("landed %v", landed)
			}
		})
	}
}

// A flaky check is rerun before the batch is bisected: the batch lands on
// the rerun, and the flake is recorded. Without retries the same history
// bisects and evicts nothing it should not, but takes longer.
func TestAFlakyCheckIsRetriedAndRecorded(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[checks]\nretries = 1\nretries_reason = \"CI has flaky browser tests\"\n")
	w.openPullRequest(1, map[string]string{"a.txt": Flaky + "\n"}, label)
	w.openPullRequest(2, file("b.txt"), label)
	w.settle(5)
	if landed := w.landed(); !slices.Equal(landed, []int{1, 2}) || len(w.gh.Landings) != 1 {
		t.Fatalf("landed %v in %d landings", landed, len(w.gh.Landings))
	}
	flakes := w.state().Flakes
	if len(flakes) != 1 || flakes[0].Check != ci || !slices.Equal(flakes[0].Entries, []domain.PullRequestNumber{1, 2}) {
		t.Fatalf("flakes = %+v", flakes)
	}
	if len(w.gh.Reruns) != 1 {
		t.Fatalf("reruns = %v", w.gh.Reruns)
	}
}

// GitHub shows a rerun's checks a little after it accepts the rerun, and the
// rerun's own events start a reconcile in between. That reconcile still sees
// the failed check, and waits for the retry it asked for: it neither evicts
// the pull request nor spends another retry.
func TestARetryWhoseChecksShowLateIsWaitedOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[checks]\nretries = 1\nretries_reason = \"CI has flaky browser tests\"\n")
	w.gh.LateReruns = true
	w.openPullRequest(1, map[string]string{"a.txt": Flaky + "\n"}, label)
	w.reconcileOK()
	w.ci()
	w.reconcileOK()
	w.reconcileOK()
	if len(w.gh.Reruns) != 1 || w.state().Entries[1] == nil {
		t.Fatalf("reruns = %v, state = %+v: the retry was not waited on", w.gh.Reruns, w.state())
	}
	w.gh.ShowReruns()
	w.ci()
	w.settle(3)
	if landed := w.landed(); !slices.Equal(landed, []int{1}) || len(w.gh.Reruns) != 1 {
		t.Fatalf("landed %v after reruns %v", landed, w.gh.Reruns)
	}
}

// A required check can fail while other jobs of its workflow run are still
// running, and GitHub refuses to rerun the workflow run until it completes.
// The retry waits for it, rather than asking for a rerun GitHub refuses and
// then waiting on a rerun that never started.
func TestARetryWaitsForTheFailedChecksWorkflowRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[checks]\nretries = 1\nretries_reason = \"CI has flaky browser tests\"\n")
	w.openPullRequest(1, map[string]string{"a.txt": Flaky + "\n"}, label)
	w.reconcileOK()
	w.ci()
	head := string(w.batch(0).Candidate)
	w.gh.SetJob(head, "slow", "pending", w.gh.Checks[head][0].WorkflowRun)
	w.reconcileOK()
	w.reconcileOK()
	if len(w.gh.Reruns) != 0 || len(w.gh.RefusedReruns) != 0 || w.state().Entries[1] == nil {
		t.Fatalf("reruns = %v, refused = %v, state = %+v: the retry did not wait for the workflow run",
			w.gh.Reruns, w.gh.RefusedReruns, w.state())
	}
	w.gh.Complete(head, "slow", "success")
	w.reconcileOK()
	if len(w.gh.Reruns) != 1 {
		t.Fatalf("reruns = %v once the workflow run completed", w.gh.Reruns)
	}
	w.ci()
	w.settle(3)
	if landed := w.landed(); !slices.Equal(landed, []int{1}) || len(w.gh.Reruns) != 1 || len(w.gh.RefusedReruns) != 0 {
		t.Fatalf("landed %v after reruns %v, refused %v", landed, w.gh.Reruns, w.gh.RefusedReruns)
	}
}

// A batch behind the first that passes holds the first's changes, so with
// optimistic landing the queue lands both at once, without waiting for the
// first; with a pending-failure depth, a first batch that failed lands the
// same way, its failure recorded as a flake.
func TestALaterBatchThatPassedLandsTheBatchesBeforeIt(t *testing.T) {
	t.Parallel()
	chain := "[capacity]\nmax_batch_size = 1\nmax_batch_size_reason = \"a chain\"\n"
	for name, tc := range map[string]struct{ config, first string }{
		"optimistic":            {"[checks]\noptimistic = true\n" + chain, ""},
		"pending failure depth": {"[checks]\npending_failure_depth = 1\npending_failure_depth_reason = \"flaky\"\n" + chain, "failure"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, tc.config)
			w.openPullRequest(1, file("a.txt"), label)
			w.openPullRequest(2, file("b.txt"), label)
			w.reconcileOK()
			w.gh.FollowPushes()
			first, second := w.gh.BatchPullRequest("merge-queue/batch-1"), w.gh.BatchPullRequest("merge-queue/batch-2")
			if first == nil || second == nil {
				t.Fatalf("no chain of two batches:\n%s", w.output)
			}
			if tc.first != "" {
				w.gh.SetCheck(first.Head, ci, tc.first)
			}
			w.gh.SetCheck(second.Head, ci, "success")
			w.reconcileOK()
			if landed := w.landed(); !slices.Equal(landed, []int{1, 2}) || len(w.gh.Landings) != 1 {
				t.Fatalf("landed %v in %d landings:\n%s", landed, len(w.gh.Landings), w.output)
			}
			if flakes := w.state().Flakes; (tc.first != "") != (len(flakes) == 1) {
				t.Fatalf("flakes = %+v", flakes)
			}
		})
	}
}

// countingLanes is a [lanes] command that records the pull requests it was
// run for, and fails while err is set.
type countingLanes struct {
	runs []domain.PullRequestNumber
	err  error
}

func (c *countingLanes) LanesOf(_ context.Context, pullRequest *domain.PullRequest) ([]string, error) {
	c.runs = append(c.runs, pullRequest.Number)
	return []string{"web"}, c.err
}

// A watch reconciles many times in one process: [lanes] command runs once
// for a pull request, and again only when its head or its changed files
// change. A run that failed is not kept.
func TestTheLaneCommandRunsOnceForAnUnchangedPullRequest(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[lanes]\ncommand = 'true'\n")
	first := w.openPullRequest(1, file("a.txt"), label)
	second := w.openStackedPullRequest(2, first, file("b.txt"), label)
	lanes := &countingLanes{}
	e := w.executor(false)
	e.Lanes = lanes
	read := func(want ...domain.PullRequestNumber) {
		t.Helper()
		lanes.runs = nil
		snapshot, err := e.ReadSnapshot(context.Background(), domain.NewState())
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(lanes.runs, want) {
			t.Fatalf("the command ran for %v, want %v", lanes.runs, want)
		}
		for number, pullRequest := range snapshot.PullRequests {
			if !slices.Equal(pullRequest.CommandLanes, []string{"web"}) {
				t.Fatalf("#%d's lanes = %v", number, pullRequest.CommandLanes)
			}
		}
	}
	read(1, 2)
	read()
	// Retargeted, #2 changes a.txt as well, and its head has not moved.
	second.Base = "main"
	read(2)
	first.Head = w.remote.PullRequest(1, w.gh.Ref("main"), file("c.txt"))
	read(1)
	first.Head = w.remote.PullRequest(1, w.gh.Ref("main"), file("d.txt"))
	lanes.err = errors.New("the tool is locked")
	if _, err := e.ReadSnapshot(context.Background(), domain.NewState()); !errors.Is(err, lanes.err) {
		t.Fatalf("err = %v", err)
	}
	lanes.err = nil
	read(1)
}

// The second stage runs only on a batch whose first stage passed: the queue
// dispatches its workflow on the batch branch, and lands once it passes.
func TestTheSecondStageRunsOnlyAfterTheFirstPassed(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[checks]\nsecond_stage_workflows = [\"e2e.yml\"]\nsecond_stage_checks = [\"e2e\"]\n")
	w.gh.Protection = []string{ci, "e2e"}
	w.gh.WorkflowJobs["e2e.yml"] = 1
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	if len(w.gh.Dispatches) != 0 {
		t.Fatalf("dispatched %v before the first stage ran", w.gh.Dispatches)
	}
	w.ci()
	w.reconcileOK()
	if !slices.Equal(w.gh.Dispatches, []string{"e2e.yml@merge-queue/batch-1"}) || len(w.landed()) != 0 {
		t.Fatalf("dispatches %v, landed %v:\n%s\n%s", w.gh.Dispatches, w.landed(), w.output, w.gh.Comment(1))
	}
	w.reconcileOK()
	if len(w.gh.Dispatches) != 1 {
		t.Fatalf("dispatched the second stage again: %v", w.gh.Dispatches)
	}
	w.gh.SetCheck(w.gh.BatchPullRequest("merge-queue/batch-1").Head, "e2e", "success")
	w.reconcileOK()
	if landed := w.landed(); !slices.Equal(landed, []int{1}) {
		t.Fatalf("landed %v", landed)
	}
}

// With [dashboard] issue, the queue keeps one issue up to date with the
// queue and its analytics, rewriting it only when its text changes.
func TestTheDashboardIssueFollowsTheQueue(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[dashboard]\nissue = true\n")
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, file("b.txt"), label)
	w.reconcileOK()
	dashboard := func() *fakegithub.PullRequest {
		var found *fakegithub.PullRequest
		for _, number := range sortedPRs(w.gh) {
			if issue := w.gh.PullRequests[number]; issue.Issue && slices.Contains(issue.Labels, "merge-queue:dashboard") {
				if found != nil {
					t.Fatalf("two dashboard issues: #%d and #%d", found.Number, issue.Number)
				}
				found = issue
			}
		}
		if found == nil {
			t.Fatal("no dashboard issue")
		}
		return found
	}
	if body := dashboard().Body; !strings.Contains(body, "[#1](https://github.com/o/r/pull/1), [#2](https://github.com/o/r/pull/2) | starting |") {
		t.Fatalf("dashboard:\n%s", body)
	}
	w.reconcileOK()
	writes := len(w.gh.Writes())
	w.reconcileOK()
	for _, write := range w.gh.Writes()[writes:] {
		if strings.HasPrefix(write, "PATCH /repos/o/r/issues/") && !strings.Contains(write, "comments") {
			t.Fatalf("rewrote an unchanged dashboard: %v", w.gh.Writes()[writes:])
		}
	}
	w.ci()
	w.settle(3)
	if body := dashboard().Body; !strings.Contains(body, "Nothing waits for a batch.") || !strings.Contains(body, "| 0 | 0 | 2 | 0 | 0 | 1 | 2.0 |") ||
		!strings.Contains(body, "<summary><b>Recently landed</b> (2)</summary>") {
		t.Fatalf("dashboard after landing:\n%s", body)
	}
}

// A repository without branch protection lists its required checks in
// [checks] required: the queue judges by them alone, landing a batch that
// passed them and never one that failed, with nothing on GitHub to refuse it.
func TestWithoutProtectionTheListedChecksDecide(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[checks]\nrequired = [\""+ci+"\"]\n")
	w.gh.Protection = nil
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, map[string]string{"b.txt": Broken}, label)
	w.settle(12)
	if landed := w.landed(); !slices.Equal(landed, []int{1}) {
		t.Fatalf("landed %v", landed)
	}
	if !strings.Contains(w.output, "Check requirements: "+ci) {
		t.Fatalf("reconcile:\n%s", w.output)
	}
	w.expectComment(2, "failed again when tested on its own")
}

// Labelled the moment it is pushed, a pull request's own CI is still running.
// With own_checks = "supersede" it is batched at once, its own CI is
// cancelled to free the runners for the batch's, and it lands on the batch's
// verdict alone, whatever its cancelled own CI reports afterwards; a broken
// one is found by the batch and evicted.
func TestSupersededOwnChecksDoNotHoldAPullRequestBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[batching]\nown_checks = \"supersede\"\n")
	for n, content := range map[int]map[string]string{1: file("f1.txt"), 2: {"f2.txt": Broken}} {
		head := w.remote.PullRequest(n, w.gh.Ref("main"), content)
		w.gh.SetCheck(head, ci, "pending")
		w.gh.AddPullRequest(&fakegithub.PullRequest{Number: n, Head: head, Labels: []string{label}})
	}
	w.reconcileOK()
	if batches := w.state().Batches; len(batches) != 1 || len(batches[0].Entries) != 2 {
		t.Fatalf("batches = %+v, want one of both pull requests", batches)
	}
	if len(w.gh.Cancelled) != 2 {
		t.Fatalf("cancelled workflow runs = %v, want each pull request's own", w.gh.Cancelled)
	}
	for _, n := range []int{1, 2} {
		checks := w.gh.Checks[w.gh.PullRequests[n].Head]
		if got := checks[len(checks)-1].Conclusion; got != "cancelled" {
			t.Fatalf("#%d's own check is %s, want cancelled", n, got)
		}
		// An `if: always()` job still runs in a cancelled workflow run, and
		// fails on the jobs cancelled before it: superseded, it says nothing.
		w.gh.SetCheck(w.gh.PullRequests[n].Head, ci, "failure")
	}
	w.ci()
	w.settle(6)
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v", got)
	}
	w.expectComment(2, "removed from the queue: "+string(domain.EvictedFailedAlone))
}

// With own_checks = "concurrent" the own checks run on beside the batch, and
// one that fails takes its pull request out and abandons the batch.
func TestConcurrentOwnChecksThatFailEvictTheirBatchedEntry(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[batching]\nown_checks = \"concurrent\"\n")
	head := w.remote.PullRequest(1, w.gh.Ref("main"), file("f1.txt"))
	w.gh.SetCheck(head, ci, "pending")
	w.gh.AddPullRequest(&fakegithub.PullRequest{Number: 1, Head: head, Labels: []string{label}})
	w.reconcileOK()
	if batches := w.state().Batches; len(batches) != 1 {
		t.Fatalf("batches = %+v, want #1 batched", batches)
	}
	if len(w.gh.Cancelled) != 0 {
		t.Fatalf("cancelled %v; concurrent own checks run on", w.gh.Cancelled)
	}
	w.gh.Complete(head, ci, "failure")
	w.reconcileOK()
	w.invariants()
	if state := w.state(); len(state.Entries) != 0 || len(state.Batches) != 0 {
		t.Fatalf("state = %+v, want #1 evicted and its batch abandoned", state)
	}
	w.expectComment(1, "removed from the queue: "+string(domain.EvictedOwnChecksFailed))
}
