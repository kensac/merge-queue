package executor_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Invariant 8, end to end: a base whose protection was removed while a
// batch was testing has no CheckRequirement left, and the candidate that
// passed the old one has passed nothing. Nothing on GitHub would refuse the
// landing now, so the reconcile itself must fail rather than land; once the
// base requires a check again, the batch lands on it.
func TestABaseThatRequiresNothingLandsNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	w.ci()
	protection := w.gh.Protection
	w.gh.Protection = nil
	if failed := w.reconcile(); !failed {
		t.Fatalf("a reconcile with no check requirement succeeded:\n%s", w.output)
	}
	if !strings.Contains(w.output, domain.ErrNoRequirementsFound.Error()) {
		t.Fatalf("the reconcile does not say that it found no check requirement:\n%s", w.output)
	}
	if landed := w.landed(); len(landed) != 0 || len(w.gh.Landings) != 0 {
		t.Fatalf("landed %v with no check requirement", landed)
	}
	if len(w.state().Batches) != 1 || w.state().Entries[1] == nil {
		t.Fatalf("the failed reconcile changed the queue: %+v", w.state())
	}
	w.gh.Protection = protection
	w.settle(3)
	if landed := w.landed(); !slices.Equal(landed, []int{1}) {
		t.Fatalf("landed %v", landed)
	}
}

// Invariant 2: an entry lands only at its queued head. A candidate that
// passed holds the head the pull request had when it was queued; a push
// after that makes what passed no longer what was approved, so the batch
// does not land, although its verdict passed and nothing on GitHub would
// refuse it. The entry is withdrawn and the others are tested again without
// it.
func TestAPassedBatchDoesNotLandOnceOneOfItsPullRequestsWasPushedTo(t *testing.T) {
	t.Parallel()
	for _, landing := range []domain.LandingStyle{domain.SquashLanding, domain.MergeLanding} {
		t.Run(string(landing), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, "[queue]\nlanding = \""+string(landing)+"\"\n")
			pushed := w.openPullRequest(1, file("a.txt"), label)
			w.openPullRequest(2, file("b.txt"), label)
			w.reconcileOK()
			w.ci()
			passed := w.batch(0)
			if !w.gh.Passed(string(passed.Candidate), ci) || !slices.Equal(passed.Entries, []domain.PullRequestNumber{1, 2}) {
				t.Fatalf("batch %d did not pass with both entries: %+v", passed.ID, passed)
			}
			pushed.Head = w.remote.PullRequest(pushed.Number, pushed.Head, file("more.txt"))
			w.gh.Pass(pushed.Head, ci)
			w.reconcileOK()
			w.invariants()
			if len(w.gh.Landings) != 0 {
				t.Fatalf("the base moved to %v, a candidate holding a head #1 no longer has:\n%s", w.gh.Landings, w.output)
			}
			w.expectComment(1, "removed from the queue: "+domain.WithdrawnNewPush.Text())
			w.settle(4)
			if landed := w.landed(); !slices.Equal(landed, []int{2}) {
				t.Fatalf("landed %v", landed)
			}
			if w.contains(w.gh.Ref("main"), "a.txt") {
				t.Fatal("#1's change is on the base, though it was pushed to after it was queued")
			}
		})
	}
}
