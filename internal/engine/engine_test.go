package engine_test

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/internal/config"
	"github.com/kensac/merge-queue/internal/engine"
	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/policy"
)

var (
	green   = model.CheckReport{Verdict: model.Success}
	pending = model.CheckReport{Verdict: model.Pending, Pending: []string{"check"}}
	red     = model.CheckReport{
		Verdict: model.Failure, Failing: []string{"check"}, URLs: map[string]string{"check": "https://ci/1"},
	}
	order  = policy.PriorityFIFO{}
	greedy = policy.Greedy{}
)

func testConfig() *config.Config {
	c := config.Default()
	c.CheckWorkflows = []string{"ci.yml"}
	c.RejectPatterns = []*regexp.Regexp{regexp.MustCompile(`(?im)^co-authored-by:`)}
	return &c
}

type option func(*model.PullRequest)

func labels(names ...string) option {
	return func(p *model.PullRequest) {
		p.Labels = map[string]bool{}
		for _, name := range names {
			p.Labels[name] = true
		}
	}
}

func checks(report model.CheckReport) option { return func(p *model.PullRequest) { p.Checks = report } }
func head(sha string) option                 { return func(p *model.PullRequest) { p.Head = sha } }

func pr(number int, options ...option) *model.PullRequest {
	p := &model.PullRequest{
		Number:   number,
		Head:     fmt.Sprintf("h%d", number),
		State:    "OPEN",
		Base:     "main",
		Labels:   map[string]bool{"ready-to-merge": true},
		Title:    fmt.Sprintf("Change %d", number),
		Author:   "someone",
		HeadRef:  fmt.Sprintf("branch-%d", number),
		HeadRepo: "o/r",
		Checks:   green,
	}
	for _, option := range options {
		option(p)
	}
	return p
}

func observe(prs ...*model.PullRequest) *engine.Observation {
	o := &engine.Observation{PRs: map[int]*model.PullRequest{}, Main: "m0",
		Reports: map[int]model.CheckReport{}, Landed: map[int]bool{}}
	for _, p := range prs {
		o.PRs[p.Number] = p
	}
	return o
}

func enqueue(state *model.State, numbers ...int) {
	for index, number := range numbers {
		state.Entries[number] = &model.Entry{
			PR: number, Head: fmt.Sprintf("h%d", number), EnqueuedAt: fmt.Sprintf("2026-01-01T00:00:%02d", index),
		}
	}
}

func limit(n int) *int { return &n }

// buildBatch forms one batch the way the runner does, with every candidate
// applying.
func buildBatch(t *testing.T, state *model.State, obs *engine.Observation, capacity int) *model.Batch {
	t.Helper()
	c := testConfig()
	spec := engine.NextBatch(state, obs, c, capacity, order, greedy)
	if spec == nil {
		return nil
	}
	id, branch := engine.Allocate(state, c)
	result := engine.BuildResult{Head: fmt.Sprintf("b%d", id), Commits: map[int]string{}, Order: spec.PRs}
	for _, n := range spec.PRs {
		result.Commits[n] = fmt.Sprintf("c%d", n)
	}
	engine.RecordBuild(state, id, branch, spec.Base, result, "now")
	return state.Batches[len(state.Batches)-1]
}

func always(*model.Batch) bool { return true }

// sync ----------------------------------------------------------------------

func TestALabelledPullRequestIsEnqueuedAtItsHead(t *testing.T) {
	state := model.NewState()
	effects := engine.Sync(state, observe(pr(1)), testConfig(), "t0")
	if !slices.Equal(effects, []engine.Effect{engine.Enqueued{PR: 1}}) {
		t.Fatalf("effects = %v", effects)
	}
	if entry := state.Entries[1]; entry.Head != "h1" || entry.EnqueuedAt != "t0" {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestAnUnlabelledPullRequestIsNotEnqueued(t *testing.T) {
	state := model.NewState()
	if effects := engine.Sync(state, observe(pr(1, labels())), testConfig(), "t0"); len(effects) != 0 {
		t.Fatalf("effects = %v", effects)
	}
	if len(state.Entries) != 0 {
		t.Fatalf("entries = %v", state.Entries)
	}
}

func TestTheHotfixLabelAloneEnqueuesWithPriority(t *testing.T) {
	state := model.NewState()
	engine.Sync(state, observe(pr(1, labels("ready-to-merge:hotfix"))), testConfig(), "t0")
	if state.Entries[1].Priority != 1 {
		t.Fatalf("priority = %d", state.Entries[1].Priority)
	}
}

func TestAnIneligiblePullRequestIsRefusedAndUnlabelled(t *testing.T) {
	cases := map[string]struct {
		pr     *model.PullRequest
		reason model.Reason
	}{
		"draft":     {pr(1, func(p *model.PullRequest) { p.Draft = true }), model.Draft},
		"base":      {pr(1, func(p *model.PullRequest) { p.Base = "release" }), model.WrongBase},
		"checks":    {pr(1, checks(red)), model.ChecksFailed},
		"admission": {pr(1, func(p *model.PullRequest) { p.Body = "x\nCo-Authored-By: a <b@c>" }), model.Admission},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			state := model.NewState()
			effects := engine.Sync(state, observe(tc.pr), testConfig(), "t0")
			if len(state.Entries) != 0 || len(effects) != 1 {
				t.Fatalf("entries = %v, effects = %v", state.Entries, effects)
			}
			removed, ok := effects[0].(engine.Dequeued)
			if !ok || removed.Reason != tc.reason || !removed.RemoveLabels {
				t.Fatalf("effect = %#v", effects[0])
			}
		})
	}
}

func TestPendingOwnChecksEnqueueButAreNotReady(t *testing.T) {
	state := model.NewState()
	obs := observe(pr(1, checks(pending)))
	engine.Sync(state, obs, testConfig(), "t0")
	if state.Entries[1] == nil {
		t.Fatal("not enqueued")
	}
	if spec := engine.NextBatch(state, obs, testConfig(), 1, order, greedy); spec != nil {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestAnEntryLeavesWhenItsPullRequestChanges(t *testing.T) {
	cases := map[string]struct {
		pr           *model.PullRequest
		reason       model.Reason
		removesLabel bool
	}{
		"gone":       {nil, model.Closed, false},
		"merged":     {pr(1, func(p *model.PullRequest) { p.State = "MERGED" }), model.Closed, false},
		"unlabelled": {pr(1, labels()), model.Unlabelled, false},
		"pushed":     {pr(1, head("new")), model.NewPush, true},
		"red":        {pr(1, checks(red)), model.ChecksFailed, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			state := model.NewState()
			enqueue(state, 1)
			obs := observe()
			if tc.pr != nil {
				obs = observe(tc.pr)
			}
			effects := engine.Sync(state, obs, testConfig(), "t1")
			if len(state.Entries) != 0 || len(effects) != 1 {
				t.Fatalf("entries = %v, effects = %v", state.Entries, effects)
			}
			removed := effects[0].(engine.Dequeued)
			if removed.Reason != tc.reason || removed.RemoveLabels != tc.removesLabel {
				t.Fatalf("effect = %#v", removed)
			}
		})
	}
}

func TestADepartingEntryDropsItsBatchAndEveryBatchBuiltOnIt(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2, 3)
	obs := observe(pr(1), pr(2), pr(3))
	state.Entries[1].BatchLimit = limit(1)
	state.Entries[2].BatchLimit = limit(1)
	first := buildBatch(t, state, obs, 3)
	second := buildBatch(t, state, obs, 3)
	if second.Base != first.Head {
		t.Fatalf("second batch is built on %s, not %s", second.Base, first.Head)
	}
	effects := engine.Sync(state, observe(pr(1, head("moved")), pr(2), pr(3)), testConfig(), "t1")
	var dropped []int
	for _, effect := range effects {
		if e, ok := effect.(engine.BatchDropped); ok {
			dropped = append(dropped, e.Batch.ID)
		}
	}
	if !slices.Equal(dropped, []int{first.ID, second.ID}) || len(state.Batches) != 0 {
		t.Fatalf("dropped = %v, batches = %v", dropped, state.Batches)
	}
	if got := slices.Sorted(maps.Keys(state.Entries)); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("entries = %v", got)
	}
}

// advance -------------------------------------------------------------------

func TestAGreenFirstBatchLandsAndItsEntriesLeave(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2)
	batch := buildBatch(t, state, observe(pr(1), pr(2)), 1)
	if !slices.Equal(batch.PRs, []int{1, 2}) || batch.Base != "m0" {
		t.Fatalf("batch = %+v", batch)
	}
	var landed []*model.Batch
	obs := observe(pr(1), pr(2))
	obs.Reports[batch.ID] = green
	effects := engine.Advance(state, obs, func(b *model.Batch) bool { landed = append(landed, b); return true })
	if len(landed) != 1 || landed[0] != batch || len(effects) != 1 {
		t.Fatalf("landed = %v, effects = %v", landed, effects)
	}
	effect := effects[0].(engine.Landed)
	if !maps.Equal(effect.Batch.Commits, map[int]string{1: "c1", 2: "c2"}) {
		t.Fatalf("commits = %v", effect.Batch.Commits)
	}
	if len(state.Entries) != 0 || len(state.Batches) != 0 {
		t.Fatalf("state = %+v", state)
	}
}

func TestABatchFormedAfterALandingBuildsOnWhatLanded(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2)
	state.Entries[1].BatchLimit = limit(1)
	obs := observe(pr(1), pr(2))
	first := buildBatch(t, state, obs, 1)
	obs.Reports[first.ID] = green
	engine.Advance(state, obs, always)
	second := buildBatch(t, state, obs, 1)
	if !slices.Equal(second.PRs, []int{2}) || second.Base != first.Head {
		t.Fatalf("second = %+v", second)
	}
}

func TestARefusedLandingKeepsTheBatch(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1)
	batch := buildBatch(t, state, observe(pr(1)), 1)
	obs := observe(pr(1))
	obs.Reports[batch.ID] = green
	if effects := engine.Advance(state, obs, func(*model.Batch) bool { return false }); len(effects) != 0 {
		t.Fatalf("effects = %v", effects)
	}
	if len(state.Batches) != 1 {
		t.Fatal("the batch was dropped")
	}
}

func TestAPendingBatchWaits(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1)
	batch := buildBatch(t, state, observe(pr(1)), 1)
	obs := observe(pr(1))
	obs.Reports[batch.ID] = pending
	if effects := engine.Advance(state, obs, always); len(effects) != 0 || len(state.Batches) != 1 {
		t.Fatalf("effects = %v", effects)
	}
}

func TestASpeculativeBatchLandsRightAfterTheOneBeforeIt(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2)
	state.Entries[1].BatchLimit = limit(1)
	obs := observe(pr(1), pr(2))
	first := buildBatch(t, state, obs, 2)
	second := buildBatch(t, state, obs, 2)
	obs.Reports[first.ID], obs.Reports[second.ID] = green, green
	var ids []int
	for _, effect := range engine.Advance(state, obs, always) {
		if e, ok := effect.(engine.Landed); ok {
			ids = append(ids, e.Batch.ID)
		}
	}
	if !slices.Equal(ids, []int{1, 2}) {
		t.Fatalf("landed = %v", ids)
	}
}

func TestAFailedSpeculativeBatchWaitsForTheBatchBeforeIt(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2)
	state.Entries[1].BatchLimit = limit(1)
	obs := observe(pr(1), pr(2))
	first := buildBatch(t, state, obs, 2)
	second := buildBatch(t, state, obs, 2)
	obs.Reports[first.ID], obs.Reports[second.ID] = pending, red
	if effects := engine.Advance(state, obs, always); len(effects) != 0 || len(state.Batches) != 2 {
		t.Fatalf("effects = %v, batches = %d", effects, len(state.Batches))
	}
}

func TestMainMovingOutsideTheQueueDropsTheChain(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1)
	batch := buildBatch(t, state, observe(pr(1)), 1)
	obs := observe(pr(1))
	obs.Main = "elsewhere"
	obs.Reports[batch.ID] = green
	effects := engine.Advance(state, obs, always)
	if len(effects) != 1 {
		t.Fatalf("effects = %v", effects)
	}
	if _, ok := effects[0].(engine.BatchDropped); !ok || len(state.Batches) != 0 || state.Entries[1] == nil {
		t.Fatalf("effects = %v, state = %+v", effects, state)
	}
}

// Recovery: a run moved the base, then died before saving its state.
func TestABatchTheBaseAlreadyContainsIsFinishedWithoutLandingAgain(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1)
	batch := buildBatch(t, state, observe(pr(1)), 1)
	obs := observe(pr(1))
	obs.Main = batch.Head
	obs.Landed[batch.ID] = true
	effects := engine.Advance(state, obs, func(*model.Batch) bool { t.Fatal("landed twice"); return false })
	if len(effects) != 1 || len(state.Entries) != 0 {
		t.Fatalf("effects = %v", effects)
	}
	if _, ok := effects[0].(engine.Landed); !ok {
		t.Fatalf("effect = %#v", effects[0])
	}
}

// bisection -----------------------------------------------------------------

func TestAFailedBatchIsRetestedInHalves(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2, 3, 4, 5)
	obs := observe(pr(1), pr(2), pr(3), pr(4), pr(5))
	batch := buildBatch(t, state, obs, 1)
	if len(batch.PRs) != 5 {
		t.Fatalf("batch = %v", batch.PRs)
	}
	obs.Reports[batch.ID] = red
	engine.Advance(state, obs, always)
	if len(state.Batches) != 0 {
		t.Fatal("the failed batch was kept")
	}
	for n := 1; n <= 5; n++ {
		if got := state.Entries[n].BatchLimit; got == nil || *got != 3 {
			t.Fatalf("#%d batch limit = %v", n, got)
		}
	}
	if retry := buildBatch(t, state, obs, 1); !slices.Equal(retry.PRs, []int{1, 2, 3}) {
		t.Fatalf("retry = %v", retry.PRs)
	}
}

// #3 breaks the build. Each round halves the batch it is in until it fails
// alone.
func TestBisectionNarrowsToThePullRequestThatFailsAlone(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2, 3, 4, 5, 6, 7, 8)
	var removed []engine.Dequeued
	for range 20 {
		var prs []*model.PullRequest
		for _, n := range state.Numbers() {
			prs = append(prs, pr(n))
		}
		obs := observe(prs...)
		batch := buildBatch(t, state, obs, 1)
		if batch == nil {
			break
		}
		obs.Reports[batch.ID] = green
		if batch.Has(3) {
			obs.Reports[batch.ID] = red
		}
		for _, effect := range engine.Advance(state, obs, always) {
			if e, ok := effect.(engine.Dequeued); ok {
				removed = append(removed, e)
			}
		}
	}
	if len(state.Entries) != 0 || len(removed) != 1 || removed[0].PR != 3 || removed[0].Reason != model.FailedAlone {
		t.Fatalf("entries = %v, removed = %+v", state.Entries, removed)
	}
	if !strings.Contains(removed[0].Detail, "https://ci/1") {
		t.Fatalf("detail = %q", removed[0].Detail)
	}
}

func TestAFailedBatchOfOneRemovesThatPullRequest(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1)
	batch := buildBatch(t, state, observe(pr(1)), 1)
	obs := observe(pr(1))
	obs.Reports[batch.ID] = red
	effects := engine.Advance(state, obs, always)
	if len(effects) != 2 {
		t.Fatalf("effects = %v", effects)
	}
	if _, ok := effects[0].(engine.BatchDropped); !ok {
		t.Fatalf("first effect = %#v", effects[0])
	}
	if e, ok := effects[1].(engine.Dequeued); !ok || e.Reason != model.FailedAlone {
		t.Fatalf("second effect = %#v", effects[1])
	}
}

// formation -----------------------------------------------------------------

func TestCapacityBoundsTheBatchesInFlight(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2)
	obs := observe(pr(1), pr(2))
	state.Entries[1].BatchLimit = limit(1)
	if buildBatch(t, state, obs, 1) == nil {
		t.Fatal("no first batch")
	}
	if buildBatch(t, state, obs, 1) != nil {
		t.Fatal("a second batch beyond capacity")
	}
}

func TestSkippedCandidatesLeaveAndTheRestFormTheBatch(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2, 3)
	c := testConfig()
	obs := observe(pr(1), pr(2), pr(3))
	spec := engine.NextBatch(state, obs, c, 1, order, greedy)
	id, branch := engine.Allocate(state, c)
	result := engine.BuildResult{
		Head: "b", Commits: map[int]string{1: "c1", 3: "c3"}, Order: []int{1, 3},
		Skipped: map[int]engine.Skip{2: {Reason: model.Conflict, Detail: "a.py"}},
	}
	effects := engine.RecordBuild(state, id, branch, spec.Base, result, "now")
	if len(effects) != 1 || effects[0].(engine.Dequeued).PR != 2 || effects[0].(engine.Dequeued).Reason != model.Conflict {
		t.Fatalf("effects = %v", effects)
	}
	if !slices.Equal(state.Batches[0].PRs, []int{1, 3}) || state.Batches[0].Branch != "merge-queue/batch-1" {
		t.Fatalf("batch = %+v", state.Batches[0])
	}
}

func TestABuildThatIncludesNothingRecordsNoBatch(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1)
	id, branch := engine.Allocate(state, testConfig())
	result := engine.BuildResult{Head: "m0", Commits: map[int]string{},
		Skipped: map[int]engine.Skip{1: {Reason: model.NoChanges}}}
	engine.RecordBuild(state, id, branch, "m0", result, "now")
	if len(state.Batches) != 0 || len(state.Entries) != 0 {
		t.Fatalf("state = %+v", state)
	}
}

func TestTheHotfixGoesFirstInTheNextBatch(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2)
	state.Entries[2].Priority = 1
	state.Entries[1].BatchLimit = limit(1)
	state.Entries[2].BatchLimit = limit(1)
	if batch := buildBatch(t, state, observe(pr(1), pr(2)), 1); !slices.Equal(batch.PRs, []int{2}) {
		t.Fatalf("batch = %v", batch.PRs)
	}
}

func TestPreemptionDropsBatchesWithoutTheHotfixOnlyWhenConfigured(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1)
	obs := observe(pr(1), pr(2))
	buildBatch(t, state, obs, 1)
	state.Entries[2] = &model.Entry{PR: 2, Head: "h2", EnqueuedAt: "later", Priority: 1}
	if effects := engine.Preempt(state, obs, testConfig(), order); len(effects) != 0 {
		t.Fatalf("effects = %v", effects)
	}
	preempting := testConfig()
	preempting.HotfixPreempts = true
	effects := engine.Preempt(state, obs, preempting, order)
	if len(effects) != 1 {
		t.Fatalf("effects = %v", effects)
	}
	if batch := buildBatch(t, state, obs, 1); !slices.Equal(batch.PRs, []int{2, 1}) {
		t.Fatalf("batch = %v", batch.PRs)
	}
}

func TestGreedyStopsAtTheTightestLimitWithoutReordering(t *testing.T) {
	entries := []*model.Entry{
		{PR: 1, Head: "a", EnqueuedAt: "1"},
		{PR: 2, Head: "b", EnqueuedAt: "2", BatchLimit: limit(2)},
		{PR: 3, Head: "c", EnqueuedAt: "3"},
	}
	numbers := func(entries []*model.Entry) []int {
		out := make([]int, len(entries))
		for i, e := range entries {
			out[i] = e.PR
		}
		return out
	}
	if got := numbers(greedy.Form(entries, 0)); !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("greedy = %v", got)
	}
	if got := numbers(greedy.Form(entries, 1)); !slices.Equal(got, []int{1}) {
		t.Fatalf("greedy capped = %v", got)
	}
	if got := numbers(policy.Single{}.Form(entries, 0)); !slices.Equal(got, []int{1}) {
		t.Fatalf("single = %v", got)
	}
}

func TestPriorityFIFOOrdersByPriorityThenArrival(t *testing.T) {
	entries := []*model.Entry{
		{PR: 1, EnqueuedAt: "3"}, {PR: 2, EnqueuedAt: "1"}, {PR: 3, EnqueuedAt: "2", Priority: 1},
	}
	got := func(entries []*model.Entry) []int {
		out := make([]int, len(entries))
		for i, e := range entries {
			out[i] = e.PR
		}
		return out
	}
	if g := got(order.Order(entries)); !slices.Equal(g, []int{3, 2, 1}) {
		t.Fatalf("priority-fifo = %v", g)
	}
	if g := got(policy.FIFO{}.Order(entries)); !slices.Equal(g, []int{2, 3, 1}) {
		t.Fatalf("fifo = %v", g)
	}
}

func TestAnUnknownPolicyNamesTheKnownOnes(t *testing.T) {
	if _, err := policy.GetFormation("nope"); err == nil || !strings.Contains(err.Error(), "greedy") {
		t.Fatalf("err = %v", err)
	}
	if _, err := policy.GetOrdering("nope"); err == nil || !strings.Contains(err.Error(), "priority-fifo") {
		t.Fatalf("err = %v", err)
	}
}

// views ---------------------------------------------------------------------

func TestViewsNumberBatchedEntriesFirstThenTheQueue(t *testing.T) {
	state := model.NewState()
	enqueue(state, 1, 2, 3)
	state.Entries[1].BatchLimit = limit(1)
	obs := observe(pr(1), pr(2), pr(3, checks(pending)))
	batch := buildBatch(t, state, obs, 1)
	views := engine.Views(state, obs, order)
	for n, want := range map[int]int{1: 1, 2: 2, 3: 3} {
		if views[n].Position != want {
			t.Fatalf("#%d position = %d", n, views[n].Position)
		}
	}
	if views[1].Batch != batch || views[3].Waiting == nil {
		t.Fatalf("views = %+v", views)
	}
	if !strings.Contains(views[3].Summary, "waiting on: check") {
		t.Fatalf("summary = %q", views[3].Summary)
	}
}
