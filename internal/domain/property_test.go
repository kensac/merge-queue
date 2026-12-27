package domain_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Randomised histories of the planner alone. internal/executor runs a few
// seeds through real git and the fake GitHub, seconds each; here GitHub and
// git are a model in memory, so every change runs hundreds of histories in
// a few seconds of one core, and each checks the invariants of docs/design.md on
// every plan and every state: what the planner asks to land (1, 2), the
// chain (3), one batch an entry (4), a reason for every departure (5),
// reconciles that stop right after a landing (6), stacks (9), isolation
// (10) and lanes (11).
//
// A failing subtest's name is its seed.

// propertySeeds is how many histories every change runs: several for each
// of the 64 combinations of settings a seed's low bits pick, at about 8ms of
// one core a history (measured on a loaded laptop; the race detector takes
// several times that, spread over the runner's cores).
const propertySeeds = 400

// propertySteps is how many events one history has before the queue is left
// to settle: long enough for batches to chain, fail, be bisected and land
// while pull requests still arrive.
const propertySteps = 80

// settleRounds bounds the reconciles a history may take to empty the queue
// once events stop. Each round every batch gets its verdict, so a round
// lands a batch or halves a failed one: far fewer are needed.
const settleRounds = 100

func TestRandomPlansKeepTheInvariants(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		// The planner is the same on every system: CI runs this in full on
		// Linux, and -short elsewhere.
		t.Skip("a sweep of the planner's logic: run in full without -short")
	}
	for seed := range uint64(propertySeeds) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			m := newModel(t, seed)
			for range propertySteps {
				m.step()
			}
			m.settle()
		})
	}
}

const (
	modelRepository = "o/r"
	modelBase       = "main"
	isolateLabel    = "isolate"
	isolatedFile    = "d.txt"
)

// modelFiles are the files a pull request changes, one each: a.txt and
// b.txt are in one lane and c.txt in another when the history has lanes,
// and d.txt isolates its pull request when the history isolates.
var modelFiles = []string{"a.txt", "b.txt", "c.txt", "shared.txt", isolatedFile}

var modelLanes = map[string][]string{"ab": {"a.txt", "b.txt"}, "c": {"c.txt"}}

// model is GitHub and git as the planner sees them.
type model struct {
	t        *testing.T
	random   *rand.Rand
	settings domain.Settings
	planner  *domain.Planner
	capacity int

	state        *domain.State
	pullRequests map[domain.PullRequestNumber]*domain.PullRequest
	now          time.Time
	commits      int

	baseHead domain.CommitSHA
	// onBase are the candidate commits the base holds.
	onBase map[domain.CommitSHA]bool
	// verdicts are the batches' verdicts so far; a batch without one is
	// still testing.
	verdicts map[domain.BatchID]domain.Verdict
	// breaks are the pull requests whose change fails CI, and broken the
	// commits that hold one.
	breaks map[domain.PullRequestNumber]bool
	broken map[domain.CommitSHA]bool
	// conflicts are the pull requests git cannot apply.
	conflicts map[domain.PullRequestNumber]bool
	// landed is the pull request each landed head belongs to, and
	// landedOrder the pull requests in the order they landed.
	landed      map[domain.CommitSHA]domain.PullRequestNumber
	landedOrder []domain.PullRequestNumber
	// openedOn is the pull request each stacked one was opened on.
	openedOn map[domain.PullRequestNumber]domain.PullRequestNumber
}

func newModel(t *testing.T, seed uint64) *model {
	settings := domain.Settings{
		Base: modelBase, QueueLabel: "ready-to-merge", HotfixLabel: "ready-to-merge:hotfix",
		BatchBranchPrefix: "merge-queue/batch-", Ordering: "priority-fifo", Formation: "greedy",
		DeleteHeadBranch: true, LandingStyle: domain.SquashLanding,
		PriorityLevels: map[string]int{"high": 5, "low": -5}, PriorityLabelPrefix: "priority:",
	}
	// Each bit of the seed turns one thing on, so every combination comes
	// up, and a failing seed says which it had.
	if seed&1 != 0 {
		settings.LandingStyle = domain.MergeLanding
	}
	if seed&2 != 0 {
		settings.IsolateLabel, settings.IsolatePaths = isolateLabel, []string{isolatedFile}
		settings.AdaptiveBatchSize = true
	}
	if seed&4 != 0 {
		settings.LanePaths = modelLanes
		settings.BatchWait = 5 * time.Minute
	}
	if seed&8 != 0 {
		settings.OptimisticLanding = true
	}
	if seed&16 != 0 {
		settings.PendingFailureDepth = 1
	}
	if seed&32 != 0 {
		settings.HotfixPreempts = true
	}
	random := rand.New(rand.NewPCG(seed, 0x6d71))
	settings.MaxBatchSize = random.IntN(4) // 0 is no bound
	planner, err := domain.NewPlanner(settings)
	if err != nil {
		t.Fatal(err)
	}
	return &model{
		t: t, random: random, settings: settings, planner: planner, capacity: 1 + random.IntN(3),
		state: domain.NewState(), pullRequests: map[domain.PullRequestNumber]*domain.PullRequest{},
		now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), baseHead: "base",
		onBase: map[domain.CommitSHA]bool{}, verdicts: map[domain.BatchID]domain.Verdict{},
		breaks: map[domain.PullRequestNumber]bool{}, broken: map[domain.CommitSHA]bool{},
		conflicts: map[domain.PullRequestNumber]bool{}, landed: map[domain.CommitSHA]domain.PullRequestNumber{},
		openedOn: map[domain.PullRequestNumber]domain.PullRequestNumber{},
	}
}

// commit is a new commit, named for what made it.
func (m *model) commit(kind string) domain.CommitSHA {
	m.commits++
	return domain.CommitSHA(fmt.Sprintf("%s-%d", kind, m.commits))
}

// pick is a pull request at random, or nil when there is none.
func (m *model) pick() *domain.PullRequest {
	if len(m.pullRequests) == 0 {
		return nil
	}
	return m.pullRequests[domain.PullRequestNumber(1+m.random.IntN(len(m.pullRequests)))]
}

// step is one event: a pull request opens or changes, CI reports, the base
// moves, or the queue reconciles.
func (m *model) step() {
	switch roll := m.random.IntN(20); {
	case roll < 5:
		m.open()
	case roll < 11:
		m.reconcile(m.random.IntN(8) == 0)
	case roll < 14:
		m.ci(func() bool { return m.random.IntN(2) == 0 })
	case roll == 14:
		if pullRequest := m.pick(); pullRequest != nil && pullRequest.State == domain.PullRequestOpen {
			pullRequest.Labels = nil
		}
	case roll == 15:
		if pullRequest := m.pick(); pullRequest != nil && pullRequest.State == domain.PullRequestOpen {
			pullRequest.Head = m.commit("pushed")
		}
	case roll == 16:
		if pullRequest := m.pick(); pullRequest != nil && pullRequest.State == domain.PullRequestOpen {
			pullRequest.State = domain.PullRequestClosed
		}
	case roll == 17:
		// Labelled again, as after an eviction.
		if pullRequest := m.pick(); pullRequest != nil && pullRequest.State == domain.PullRequestOpen {
			pullRequest.Labels = []domain.LabelName{m.settings.QueueLabel}
		}
	case roll == 18:
		m.baseHead = m.commit("outside")
	case roll == 19:
		if pullRequest := m.pick(); pullRequest != nil {
			pullRequest.OwnVerdict = domain.Verdict{Outcome: domain.Passed}
		}
	}
}

func (m *model) open() {
	number := domain.PullRequestNumber(len(m.pullRequests) + 1)
	pullRequest := &domain.PullRequest{
		Number: number, State: domain.PullRequestOpen, Head: m.commit("head"),
		HeadBranch: domain.BranchName(fmt.Sprintf("branch-%d", number)), HeadRepository: modelRepository,
		BaseBranch: modelBase, Labels: []domain.LabelName{m.settings.QueueLabel},
		Title: fmt.Sprintf("Change %d", number), Author: "someone",
		OwnVerdict:   domain.Verdict{Outcome: domain.Passed},
		ChangedFiles: []string{modelFiles[m.random.IntN(len(modelFiles))]},
	}
	switch roll := m.random.IntN(20); {
	case roll < 3:
		m.breaks[number] = true
	case roll == 3:
		m.conflicts[number] = true
	case roll == 4:
		pullRequest.OwnVerdict = domain.Verdict{Outcome: domain.Failed, Failed: []domain.CheckName{"check"}}
	case roll < 7:
		pullRequest.OwnVerdict = domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"check"}}
	}
	if m.random.IntN(6) == 0 {
		pullRequest.Labels = []domain.LabelName{m.settings.HotfixLabel}
	}
	if m.random.IntN(5) == 0 {
		pullRequest.Labels = append(pullRequest.Labels, isolateLabel)
	}
	if m.random.IntN(4) == 0 {
		pullRequest.Labels = append(pullRequest.Labels, []domain.LabelName{"priority:high", "priority:low"}[m.random.IntN(2)])
	}
	if on := m.pick(); on != nil && on.State == domain.PullRequestOpen && m.random.IntN(3) == 0 {
		pullRequest.BaseBranch = on.HeadBranch
		m.openedOn[number] = on.Number
	}
	m.pullRequests[number] = pullRequest
}

// ci gives a verdict to the batches still testing that chosen picks: failed
// when the candidate holds a change that breaks CI, and now and then when
// it does not (a flake); passed otherwise.
func (m *model) ci(chosen func() bool) {
	for _, batch := range m.state.Batches {
		if _, judged := m.verdicts[batch.ID]; judged || !chosen() {
			continue
		}
		if m.broken[batch.Candidate] || m.random.IntN(12) == 0 {
			m.verdicts[batch.ID] = domain.Verdict{
				Outcome: domain.Failed, Failed: []domain.CheckName{"check"},
				Newest: map[domain.CheckName]domain.Check{"check": {
					Name: "check", State: domain.CheckFailed, Link: "https://ci.example/check/1",
				}},
			}
			continue
		}
		m.verdicts[batch.ID] = domain.Verdict{Outcome: domain.Passed}
	}
}

// snapshot is what a reconcile reads now. The pull requests are copies: a
// plan is applied to the model only through its actions.
func (m *model) snapshot() *domain.Snapshot {
	snapshot := &domain.Snapshot{
		Repository: modelRepository, Requirements: []domain.CheckRequirement{{Name: "check"}},
		PullRequests: map[domain.PullRequestNumber]*domain.PullRequest{}, BaseHead: m.baseHead,
		BatchVerdicts: map[domain.BatchID]domain.Verdict{}, OpenBatchPullRequests: map[domain.BranchName]bool{},
		LandedBatches: map[domain.BatchID]bool{},
		Capacity:      m.capacity, CapacityReason: "the history's", Now: m.now.Format("2006-01-02T15:04:05-07:00"),
	}
	for number, pullRequest := range m.pullRequests {
		copied := *pullRequest
		copied.Labels = slices.Clone(pullRequest.Labels)
		snapshot.PullRequests[number] = &copied
	}
	unrecorded := true
	for _, batch := range m.state.Batches {
		if verdict, judged := m.verdicts[batch.ID]; judged {
			snapshot.BatchVerdicts[batch.ID] = verdict
		} else {
			snapshot.BatchVerdicts[batch.ID] = domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"check"}}
		}
		snapshot.OpenBatchPullRequests[batch.Branch] = true
		snapshot.BatchBranches = append(snapshot.BatchBranches, batch.Branch)
		// From the first, as the executor reads them.
		if unrecorded = unrecorded && m.onBase[batch.Candidate]; unrecorded {
			snapshot.LandedBatches[batch.ID] = true
		}
	}
	return snapshot
}

// reconcile plans one reconcile as the executor steps it and applies it to
// the model, checking each landing it asks for and the state it leaves.
// stops: the reconcile stops at some action after its first landing, if it
// makes one, and its state is not saved.
func (m *model) reconcile(stops bool) {
	m.t.Helper()
	m.now = m.now.Add(time.Minute)
	before := m.state
	r := m.planner.Begin(before, m.snapshot())
	r.AdmitAndWithdraw()
	for landing := r.NextLanding(); landing != nil; landing = r.NextLanding() {
		m.checkLanding(before, landing)
		if !stops && m.random.IntN(10) == 0 {
			r.RecordLanding(false) // protection refused
			continue
		}
		planned := len(r.Actions())
		m.land(before, landing)
		r.RecordLanding(true)
		if stops {
			// Every action before the landing was applied, and some of
			// those that follow it.
			applied := planned + m.random.IntN(len(r.Actions())-planned+1)
			m.apply(r.Actions()[:applied])
			return
		}
	}
	r.PreemptForHotfix()
	for build := r.NextBatch(); build != nil; build = r.NextBatch() {
		r.RecordBatchBuilt(m.build(build))
	}
	plan := r.Finish()
	m.apply(plan.Actions)
	m.state = plan.State
	m.checkDepartures(before, plan)
	m.checkState()
}

// checkLanding checks invariants 1 and 2 on a landing the planner asks for:
// the candidate is a batch's, that batch passed, the chain from the base
// head to it is whole, and every entry it lands is at the head its pull
// request has, which never landed before.
func (m *model) checkLanding(before *domain.State, landing *domain.FastForwardBase) {
	m.t.Helper()
	on := m.baseHead
	for _, batch := range before.Batches {
		if m.onBase[batch.Candidate] {
			continue // landed by a reconcile that stopped; the base moved on from it
		}
		if batch.BatchBase != on {
			m.t.Fatalf("asked to land %s through batch %d, built on %s: the chain from the base head %s breaks there",
				landing.Candidate, batch.ID, batch.BatchBase, m.baseHead)
		}
		for _, number := range batch.Entries {
			entry, pullRequest := before.Entries[number], m.pullRequests[number]
			if entry == nil || pullRequest.Head != entry.QueuedHead || pullRequest.State != domain.PullRequestOpen {
				m.t.Fatalf("asked to land %s through batch %d, which holds %s: no longer the entry that was queued (%+v, %+v)",
					landing.Candidate, batch.ID, number, entry, pullRequest)
			}
			if _, landed := m.landed[entry.QueuedHead]; landed {
				m.t.Fatalf("asked to land %s at %s, which already landed", number, entry.QueuedHead)
			}
		}
		on = batch.Candidate
		if batch.Candidate != landing.Candidate {
			continue
		}
		if verdict := m.verdicts[batch.ID]; verdict.Outcome != domain.Passed {
			m.t.Fatalf("asked to land batch %d, whose verdict is %q", batch.ID, verdict.Outcome)
		}
		if m.broken[batch.Candidate] {
			m.t.Fatalf("asked to land batch %d, whose candidate breaks CI", batch.ID)
		}
		return
	}
	m.t.Fatalf("asked to land %s, which is no batch's candidate: %+v", landing.Candidate, before.Batches)
}

// land moves the base to the candidate: every batch up to it is on the
// base, and under the merge landing GitHub marks their pull requests merged.
func (m *model) land(before *domain.State, landing *domain.FastForwardBase) {
	for _, batch := range before.Batches {
		if !m.onBase[batch.Candidate] {
			m.onBase[batch.Candidate] = true
			for _, number := range batch.Entries {
				pullRequest := m.pullRequests[number]
				m.landed[pullRequest.Head] = number
				m.landedOrder = append(m.landedOrder, number)
				if m.settings.LandingStyle == domain.MergeLanding && pullRequest.BaseBranch == modelBase {
					pullRequest.State = domain.PullRequestMerged
				}
			}
		}
		if batch.Candidate == landing.Candidate {
			break
		}
	}
	m.baseHead = landing.Candidate
}

// build is git building a batch: a pull request that conflicts is left out,
// as is one whose head the base already holds.
func (m *model) build(build *domain.BuildBatch) domain.BuildOutcome {
	outcome := domain.BuildOutcome{
		Candidate: build.BatchBase, EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{},
		LeftOut: map[domain.PullRequestNumber]domain.LeftOut{},
	}
	breaks := m.broken[build.BatchBase]
	for _, candidate := range build.Candidates {
		switch _, landed := m.landed[candidate.Head]; {
		case landed:
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{Reason: domain.EvictedNoChanges}
			continue
		case m.conflicts[candidate.Entry]:
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch"}
			continue
		}
		outcome.Applied = append(outcome.Applied, candidate.Entry)
		outcome.EntryCommits[candidate.Entry] = m.commit("entry")
		breaks = breaks || m.breaks[candidate.Entry]
	}
	if len(outcome.Applied) > 0 {
		outcome.Candidate = m.commit("candidate")
		m.broken[outcome.Candidate] = breaks
	}
	return outcome
}

// apply does to the pull requests what the actions do on GitHub.
func (m *model) apply(actions []domain.Action) {
	for _, action := range actions {
		switch act := action.(type) {
		case domain.RemoveLabels:
			pullRequest := m.pullRequests[act.Entry]
			pullRequest.Labels = slices.DeleteFunc(pullRequest.Labels, func(carried domain.LabelName) bool {
				return slices.ContainsFunc(act.Labels, carried.Is)
			})
		case domain.ClosePullRequest:
			if pullRequest := m.pullRequests[act.Entry]; pullRequest.State == domain.PullRequestOpen {
				pullRequest.State = domain.PullRequestClosed
			}
		case domain.RetargetPullRequest:
			pullRequest := m.pullRequests[act.Entry]
			pullRequest.BaseBranch = act.Base
			if _, landed := m.landed[pullRequest.Head]; landed && m.settings.LandingStyle == domain.MergeLanding &&
				pullRequest.State == domain.PullRequestOpen {
				pullRequest.State = domain.PullRequestMerged
			}
		}
	}
}

// checkDepartures checks invariant 5, and that the queue says an entry
// landed only when the base holds it: every entry the reconcile took out
// of the state landed or departed with a known reason.
func (m *model) checkDepartures(before *domain.State, plan domain.Plan) {
	m.t.Helper()
	departed := map[domain.PullRequestNumber]bool{}
	saidLanded := map[domain.PullRequestNumber]bool{}
	for _, event := range plan.Events {
		switch e := event.(type) {
		case domain.EntryDeparted:
			if e.Reason == nil || !knownReason(e.Reason) {
				m.t.Fatalf("%s departed without a known reason: %+v", e.Entry, e)
			}
			departed[e.Entry] = true
		case domain.BatchLanded:
			if !m.onBase[e.Batch.Candidate] {
				m.t.Fatalf("batch %d is said to have landed, and the base does not hold %s", e.Batch.ID, e.Batch.Candidate)
			}
			for _, number := range e.Batch.Entries {
				saidLanded[number] = true
			}
		}
	}
	for number, entry := range before.Entries {
		if plan.State.Entries[number] != nil {
			continue
		}
		_, landed := m.landed[entry.QueuedHead]
		switch {
		case saidLanded[number] && departed[number]:
			m.t.Fatalf("%s both landed and departed", number)
		case saidLanded[number] && !landed:
			m.t.Fatalf("%s is said to have landed, and its queued head %s is not on the base", number, entry.QueuedHead)
		case !saidLanded[number] && !departed[number]:
			m.t.Fatalf("%s left the queue without landing and without a reason", number)
		case departed[number] && landed:
			m.t.Fatalf("%s landed at %s, and the queue says it departed", number, entry.QueuedHead)
		}
	}
}

func knownReason(reason domain.DepartureReason) bool {
	for _, known := range domain.WithdrawalReasons {
		if reason == domain.DepartureReason(known) {
			return true
		}
	}
	for _, known := range domain.EvictionReasons {
		if reason == domain.DepartureReason(known) {
			return true
		}
	}
	return false
}

// stackedOn is the pull request one targets the head branch of now, or nil.
func (m *model) stackedOn(pullRequest *domain.PullRequest) *domain.PullRequest {
	if pullRequest.BaseBranch == modelBase {
		return nil
	}
	for number := domain.PullRequestNumber(1); int(number) <= len(m.pullRequests); number++ {
		if parent := m.pullRequests[number]; parent.HeadBranch == pullRequest.BaseBranch && number != pullRequest.Number {
			return parent
		}
	}
	return nil
}

func (m *model) isolated(pullRequest *domain.PullRequest) bool {
	if m.settings.IsolateLabel == "" {
		return false
	}
	return pullRequest.HasLabel(isolateLabel) || slices.Contains(pullRequest.ChangedFiles, isolatedFile)
}

// lane is a pull request's lane, worked out without the planner's globs:
// each changes one file, which is in at most one lane.
func (m *model) lane(pullRequest *domain.PullRequest) string {
	for name, files := range m.settings.LanePaths {
		if slices.Contains(files, pullRequest.ChangedFiles[0]) {
			return name
		}
	}
	return ""
}

// checkState checks what must hold of every state a reconcile saves:
// invariants 3, 4, 9, 10 and 11, that every entry is still pinned to the
// head its pull request has, and that what the state keeps stays bounded.
func (m *model) checkState() {
	m.t.Helper()
	state := m.state
	on := m.baseHead
	position := map[domain.PullRequestNumber]int{}
	for _, batch := range state.Batches {
		if batch.BatchBase != on {
			m.t.Fatalf("batch %d is built on %s, not on %s, the commit before it in the chain", batch.ID, batch.BatchBase, on)
		}
		on = batch.Candidate
		if len(batch.Entries) == 0 {
			m.t.Fatalf("batch %d holds no entry", batch.ID)
		}
		lanes := map[string]bool{}
		for _, number := range batch.Entries {
			if _, batched := position[number]; batched {
				m.t.Fatalf("%s is in two batches: %+v", number, state.Batches)
			}
			position[number] = len(position)
			if state.Entries[number] == nil {
				m.t.Fatalf("batch %d holds %s, which is not in the queue", batch.ID, number)
			}
			pullRequest := m.pullRequests[number]
			if len(batch.Entries) > 1 && m.isolated(pullRequest) {
				m.t.Fatalf("batch %d holds %s, to isolate, with others: %v", batch.ID, number, batch.Entries)
			}
			lanes[m.lane(pullRequest)] = true
		}
		if len(lanes) > 1 {
			m.t.Fatalf("batch %d holds entries of lanes %v: %v", batch.ID, lanes, batch.Entries)
		}
		if m.settings.MaxBatchSize > 0 && len(batch.Entries) > m.settings.MaxBatchSize {
			m.t.Fatalf("batch %d holds %d entries, over max_batch_size %d", batch.ID, len(batch.Entries), m.settings.MaxBatchSize)
		}
	}
	if len(state.Batches) > m.capacity {
		m.t.Fatalf("%d batches are testing, over the capacity %d", len(state.Batches), m.capacity)
	}
	for number, entry := range state.Entries {
		pullRequest := m.pullRequests[number]
		if pullRequest.State != domain.PullRequestOpen || pullRequest.Head != entry.QueuedHead {
			m.t.Fatalf("%s is queued at %s, and its pull request is %s at %s", number, entry.QueuedHead, pullRequest.State, pullRequest.Head)
		}
	}
	for number, at := range position {
		parent := m.stackedOn(m.pullRequests[number])
		if parent == nil {
			continue
		}
		parentAt, batched := position[parent.Number]
		switch {
		case batched && parentAt > at:
			m.t.Fatalf("%s is batched ahead of %s, which it is stacked on", number, parent.Number)
		case !batched && state.Entries[parent.Number] != nil:
			m.t.Fatalf("%s is batched while %s, which it is stacked on, is queued unbatched", number, parent.Number)
		}
	}
	if len(state.Landed) > domain.MaxLanded || len(state.History) > domain.MaxHistory || len(state.Flakes) > domain.MaxFlakes {
		m.t.Fatalf("the state keeps %d landed, %d exits and %d flakes, over its bounds", len(state.Landed), len(state.History),
			len(state.Flakes))
	}
}

// labelledOpen reports whether an open pull request still asks to be queued.
func (m *model) labelledOpen() bool {
	for _, pullRequest := range m.pullRequests {
		if pullRequest.State == domain.PullRequestOpen && pullRequest.HasLabel(m.settings.QueueLabels()...) {
			return true
		}
	}
	return false
}

// settle lets the queue empty: own checks pass, every batch gets its
// verdict each round, nothing stops or is refused by chance for long. Then
// every pull request is accounted for and every stack landed in order.
func (m *model) settle() {
	m.t.Helper()
	for _, pullRequest := range m.pullRequests {
		if pullRequest.OwnVerdict.Outcome == domain.Pending {
			pullRequest.OwnVerdict = domain.Verdict{Outcome: domain.Passed}
		}
	}
	settled := false
	for round := 0; round < settleRounds && !settled; round++ {
		m.now = m.now.Add(m.settings.BatchWait)
		m.reconcile(false)
		m.ci(func() bool { return true })
		settled = len(m.state.Entries) == 0 && len(m.state.Batches) == 0 && !m.labelledOpen()
	}
	if !settled {
		encoded, _ := m.state.Encode()
		m.t.Fatalf("the queue did not settle in %d rounds:\n%s", settleRounds, encoded)
	}
	at := map[domain.PullRequestNumber]int{}
	for i, number := range m.landedOrder {
		if m.breaks[number] {
			m.t.Fatalf("%s landed although it breaks CI", number)
		}
		if _, twice := at[number]; twice && m.settings.LandingStyle == domain.SquashLanding {
			m.t.Fatalf("%s landed twice, and a squashed pull request is closed when it lands: %v", number, m.landedOrder)
		}
		at[number] = i
	}
	for _, number := range m.landedOrder {
		parent, stacked := m.openedOn[number]
		if !stacked {
			continue
		}
		if parentAt, parentLanded := at[parent]; !parentLanded || parentAt > at[number] {
			m.t.Fatalf("%s landed before %s, which it was opened stacked on (landed %v)", number, parent, m.landedOrder)
		}
	}
}
