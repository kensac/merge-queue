package domain_test

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// What a plan leaves in the state that a golden plan's transcript does not
// show: the history, the landed heads, the bounds on what is kept, and the
// marks that stop the next reconcile from doing something twice.

// A landing is remembered twice over: as an exit in the history, for the
// analytics, and as a landed head, for the pull requests stacked on it that
// are queued later.
func TestALandingIsRememberedInTheHistoryAndAmongTheLandedHeads(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.queued(1, 2)
	f.batch(&passed, 1, 2)
	plan, _ := f.plan()
	for _, number := range []domain.PullRequestNumber{1, 2} {
		if head, want := plan.State.LandedHead(number), domain.CommitSHA(fmt.Sprintf("h%d", number)); head != want {
			t.Errorf("%s's landed head is %q, want %q", number, head, want)
		}
	}
	if len(plan.State.History) != 2 {
		t.Fatalf("history = %+v", plan.State.History)
	}
	want := domain.Exit{
		PullRequest: 1, Kind: domain.ExitLanded, QueuedAt: "2026-01-01T00:00:00+00:00", At: f.snapshot.Now,
		Batch: 1, BatchSize: 2, TestedSince: "2026-01-01T00:05:00+00:00", Title: "Change 1", Author: "someone",
	}
	if got := plan.State.History[0]; got != want {
		t.Fatalf("exit = %+v, want %+v", got, want)
	}
}

// The history tells an eviction, which the queue decided, from a
// withdrawal, which the pull request's change did: the dashboard offers to
// requeue only the first.
func TestADepartureIsRememberedAsAnEvictionOrAWithdrawal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.queued(1, 2)
	f.snapshot.PullRequests[1].OwnVerdict = failed
	f.snapshot.PullRequests[2].Labels = nil
	plan, _ := f.plan()
	kinds := map[domain.PullRequestNumber]domain.Exit{}
	for _, exit := range plan.State.History {
		kinds[exit.PullRequest] = exit
	}
	if got := kinds[1]; got.Kind != domain.ExitEvicted || got.Reason != domain.EvictedOwnChecksFailed.Text() {
		t.Errorf("#1, whose own checks failed, left as %+v", got)
	}
	if got := kinds[2]; got.Kind != domain.ExitWithdrawn || got.Reason != domain.WithdrawnUnlabelled.Text() {
		t.Errorf("#2, whose label was removed, left as %+v", got)
	}
}

// The state outlives every reconcile, so each list it keeps is bounded: past
// MaxHistory, MaxLanded and MaxFlakes the oldest go, exactly as many as
// came in, and the newest stay. All of them are recent, since an old exit or
// flake is dropped before its list is full.
func TestTheStateKeepsOnlyTheNewestExitsLandedHeadsAndFlakes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// Numbers no pull request of the fixture has.
	const old = 1000
	for i := range domain.MaxHistory {
		f.state.History = append(f.state.History, domain.Exit{PullRequest: domain.PullRequestNumber(old + i), Kind: domain.ExitLanded, At: f.snapshot.Now})
	}
	for i := range domain.MaxLanded {
		f.state.Landed = append(f.state.Landed, domain.LandedEntry{PullRequest: domain.PullRequestNumber(old + i), Head: "old"})
	}
	for i := range domain.MaxFlakes {
		f.state.Flakes = append(f.state.Flakes, domain.Flake{Check: "old", Batch: domain.BatchID(old + i), At: f.snapshot.Now})
	}
	f.queued(1)
	// A retried batch that passed: one exit, one landed head and one flake.
	batch := f.batch(&passed, 1)
	batch.Retries, batch.FlakyCandidates = 1, []domain.CheckName{"check"}
	plan, _ := f.plan()

	history, landed, flakes := plan.State.History, plan.State.Landed, plan.State.Flakes
	if len(history) != domain.MaxHistory || history[0].PullRequest != old+1 || history[len(history)-1].PullRequest != 1 {
		t.Errorf("history holds %d exits, from %s to %s", len(history), history[0].PullRequest, history[len(history)-1].PullRequest)
	}
	if len(landed) != domain.MaxLanded || landed[0].PullRequest != old+1 || landed[len(landed)-1].PullRequest != 1 {
		t.Errorf("landed holds %d heads, from %s to %s", len(landed), landed[0].PullRequest, landed[len(landed)-1].PullRequest)
	}
	if len(flakes) != domain.MaxFlakes || flakes[0].Batch != old+1 || flakes[len(flakes)-1].Batch != batch.ID {
		t.Errorf("flakes holds %d, from batch %d to batch %d", len(flakes), flakes[0].Batch, flakes[len(flakes)-1].Batch)
	}
}

// The second stage is dispatched once: the batch is marked, and the next
// reconcile, which still sees only the second stage pending, starts nothing.
func TestTheSecondStageStartedIsNotStartedAgainByTheNextReconcile(t *testing.T) {
	t.Parallel()
	waitingForE2E := domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"e2e"}}
	secondStage := func(f *fixture) {
		f.settings.SecondStageChecks = []domain.CheckName{"e2e"}
		f.settings.SecondStageWorkflows = []string{"e2e.yml"}
	}
	dispatches := func(plan domain.Plan) (count int) {
		for _, action := range plan.Actions {
			if _, ok := action.(domain.DispatchWorkflow); ok {
				count++
			}
		}
		return count
	}
	f := newFixture(t)
	secondStage(f)
	f.queued(1)
	f.batch(&waitingForE2E, 1)
	first, transcript := f.plan()
	if dispatches(first) != 1 || !first.State.Batches[0].SecondStage {
		t.Fatalf("the second stage was not started and marked:\n%s", transcript)
	}

	next := newFixture(t)
	secondStage(next)
	next.state, next.snapshot.PullRequests = first.State, f.snapshot.PullRequests
	next.snapshot.BatchVerdicts[1] = waitingForE2E
	next.snapshot.OpenBatchPullRequests["merge-queue/batch-1"] = true
	next.snapshot.BatchBranches = []domain.BranchName{"merge-queue/batch-1"}
	if again, transcript := next.plan(); len(again.Actions) != 0 {
		t.Fatalf("the next reconcile acted again:\n%s", transcript)
	}
}

// A batch pull request says why it holds its pull requests when the batch
// recorded it; a batch from a state written before it did says nothing
// rather than an empty reason.
func TestABatchPullRequestSaysWhyOnlyWhenItsBatchRecordedWhy(t *testing.T) {
	t.Parallel()
	bodyWith := func(why string) string {
		f := newFixture(t)
		f.queued(1)
		batch := f.batch(&pending, 1)
		batch.Why = why
		f.snapshot.OpenBatchPullRequests[batch.Branch] = false
		plan, transcript := f.plan()
		for _, action := range plan.Actions {
			if open, ok := action.(domain.OpenBatchPullRequest); ok {
				return open.Body
			}
		}
		t.Fatalf("no batch pull request was opened:\n%s", transcript)
		return ""
	}
	if body := bodyWith("the only ready entry"); !strings.HasSuffix(body, "- #1: `c1`\n\nWhy these pull requests: the only ready entry.\n") {
		t.Errorf("body = %q", body)
	}
	if body := bodyWith(""); !strings.HasSuffix(body, "- #1: `c1`\n") {
		t.Errorf("without a reason, body = %q", body)
	}
}

// ViewEntry answers /queue status from a snapshot holding one pull request;
// an entry whose pull request it could not read is not viewed, rather than
// read through a nil pull request.
func TestAnEntryWhosePullRequestWasNotReadIsNotViewed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.queued(1, 2)
	delete(f.snapshot.PullRequests, 2)
	planner, err := domain.NewPlanner(f.settings)
	if err != nil {
		t.Fatal(err)
	}
	if view, ok := planner.ViewEntry(f.state, f.snapshot, 1); !ok || view.Position != 1 || view.Total != 2 {
		t.Errorf("#1 is viewed as %+v, %v", view, ok)
	}
	if _, ok := planner.ViewEntry(f.state, f.snapshot, 2); ok {
		t.Error("#2, whose pull request was not read, was viewed")
	}
	if _, ok := planner.ViewEntry(f.state, f.snapshot, 3); ok {
		t.Error("#3, which is not queued, was viewed")
	}
}

// The state file can be edited by hand, and is shared with v1: a batch may
// name a pull request the state has no entry for. Every decision on such a
// batch still plans, and none acts on the entry that is not there.
func TestABatchNamingAPullRequestWithNoEntryIsStillPlanned(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		setUp func(f *fixture)
		// events are what the plan records, in order.
		events []string
	}{
		"it lands, with no commit status for a head the state does not know": {
			setUp: func(f *fixture) {
				f.queued(1, 2)
				f.batch(&passed, 1, 2)
				delete(f.state.Entries, 2)
				f.snapshot.PullRequests[2].Labels = nil
			},
			events: []string{"landed batch 1 (#1, #2)"},
		},
		"it fails alone, and is abandoned with nothing to evict": {
			setUp: func(f *fixture) {
				f.queued(1)
				f.batch(&failed, 1)
				delete(f.state.Entries, 1)
				f.snapshot.PullRequests[1].Labels = nil
			},
			events: []string{"abandoned batch 1: batch 1 failed: [check](https://ci.example/check/41)"},
		},
		"it fails with another, which alone is retested": {
			setUp: func(f *fixture) {
				f.snapshot.Capacity = 0
				f.queued(1, 2)
				f.batch(&failed, 1, 2)
				delete(f.state.Entries, 2)
				f.snapshot.PullRequests[2].Labels = nil
			},
			events: []string{"abandoned batch 1: batch 1 failed: [check](https://ci.example/check/41)"},
		},
		"it carries no hotfix, and is preempted by one waiting": {
			setUp: func(f *fixture) {
				f.settings.HotfixPreempts = true
				f.snapshot.Capacity = 0
				f.queued(1, 2)
				f.batch(&pending, 1)
				delete(f.state.Entries, 1)
				f.snapshot.PullRequests[1].Labels = nil
				f.snapshot.PullRequests[2].Labels = []domain.LabelName{"ready-to-merge:hotfix"}
			},
			events: []string{"abandoned batch 1: a hotfix is waiting"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setUp(f)
			plan, transcript := f.plan()
			var events []string
			for _, event := range plan.Events {
				events = append(events, event.Describe())
			}
			if strings.Join(events, "\n") != strings.Join(tc.events, "\n") {
				t.Errorf("events = %q, want %q\n%s", events, tc.events, transcript)
			}
			for _, action := range plan.Actions {
				if status, ok := action.(domain.SetCommitStatus); ok && status.Commit == "" {
					t.Errorf("a commit status was set on no commit: %+v\n%s", status, transcript)
				}
			}
		})
	}
}

// The issues freezing the queue are remembered in order, however GitHub
// listed them, so the next reconcile announces only a freeze that is new;
// and forgotten when the last one ends.
func TestTheFreezesAreRememberedInOrderAndForgottenWhenTheyEnd(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.snapshot.Freezes = []domain.Freeze{{Issue: 9, Title: "Release 2.0 in progress"}, {Issue: 3, Title: "Incident"}}
	frozen, _ := f.plan()
	if !slices.Equal(frozen.State.Frozen, []domain.IssueNumber{3, 9}) {
		t.Fatalf("frozen by %v", frozen.State.Frozen)
	}
	thawed := newFixture(t)
	thawed.state = frozen.State
	if plan, _ := thawed.plan(); len(plan.State.Frozen) != 0 {
		t.Fatalf("still frozen by %v", plan.State.Frozen)
	}
}

// A pull request the reconcile retargets at the base is stacked on nothing
// from then on: the dashboard the same reconcile writes does not show it
// stacked on a pull request that has landed.
func TestAPullRequestRetargetedAtTheBaseIsNoLongerShownAsStacked(t *testing.T) {
	t.Parallel()
	// #2 waits for its own checks, so it is still in the queue's table.
	stackedOnOne := func(p *domain.PullRequest) { p.BaseBranch, p.OwnVerdict = "branch-1", pending }
	cases := map[string]func(f *fixture){
		"the one below lands in this reconcile": func(f *fixture) {
			f.pullRequest(2, stackedOnOne)
			f.queued(1, 2)
			f.batch(&passed, 1)
		},
		"the one below landed before it was queued": func(f *fixture) {
			f.pullRequest(1, func(p *domain.PullRequest) { p.State, p.Labels = domain.PullRequestClosed, nil })
			f.pullRequest(2, stackedOnOne)
			f.state.Landed = []domain.LandedEntry{{PullRequest: 1, Head: "h1"}}
		},
	}
	for name, setUp := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.settings.Dashboard, f.settings.DashboardLabel = true, "merge-queue:dashboard"
			setUp(f)
			plan, transcript := f.plan()
			var retargeted bool
			var dashboard string
			for _, action := range plan.Actions {
				switch act := action.(type) {
				case domain.RetargetPullRequest:
					retargeted = retargeted || act.Entry == 2
				case domain.WriteDashboard:
					dashboard = act.Body
				}
			}
			if !retargeted || !strings.Contains(dashboard, "### Queue") {
				t.Fatalf("#2 was not retargeted, or no dashboard was written:\n%s\n%s", transcript, dashboard)
			}
			if strings.Contains(dashboard, "Stacked on") {
				t.Fatalf("the dashboard shows #2 as stacked:\n%s", dashboard)
			}
		})
	}
}

// An entry is queued at the reconcile's time, which orders it behind the
// entries queued before it and starts its [batching] wait.
func TestAnEntryIsQueuedAtTheTimeOfTheReconcile(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.pullRequest(1)
	plan, _ := f.plan()
	if entry := plan.State.Entries[1]; entry == nil || entry.QueuedAt != f.snapshot.Now {
		t.Fatalf("entry = %+v, want it queued at %s", entry, f.snapshot.Now)
	}
}

// A label the queue creates is coloured by what it does, as the labels the
// setup documents are: queueing green, the hotfix red, a priority yellow,
// the freeze blue.
func TestAMissingLabelIsCreatedInTheColourOfItsKind(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.settings.PriorityLevels = map[string]int{"high": 2}
	f.settings.PriorityLabelPrefix = "priority:"
	f.settings.FreezeLabel = "merge-queue:freeze"
	want := map[domain.LabelName]string{
		"ready-to-merge": "0e8a16", "ready-to-merge:hotfix": "b60205", "priority:high": "fbca04", "merge-queue:freeze": "1d76db",
	}
	for label := range want {
		f.snapshot.MissingLabels = append(f.snapshot.MissingLabels, label)
	}
	plan, _ := f.plan()
	got := map[domain.LabelName]string{}
	for _, action := range plan.Actions {
		if create, ok := action.(domain.CreateLabel); ok {
			got[create.Label] = create.Colour
		}
	}
	if !maps.Equal(got, want) {
		t.Fatalf("colours = %v, want %v", got, want)
	}
}
