package domain

import (
	"fmt"
	"slices"
	"strings"
)

// Planner decides reconciles. It is pure: everything it knows comes from the
// State and the Snapshot it is given, and everything it decides is in the
// Plan it returns.
type Planner struct {
	settings  Settings
	ordering  Ordering
	formation Formation
}

// NewPlanner is a planner for the settings.
func NewPlanner(settings Settings) (*Planner, error) {
	ordering, err := OrderingNamed(settings.Ordering)
	if err != nil {
		return nil, err
	}
	formation, err := FormationNamed(settings.Formation)
	if err != nil {
		return nil, err
	}
	return &Planner{settings: settings, ordering: ordering, formation: formation}, nil
}

// Settings are the planner's settings.
func (p *Planner) Settings() Settings { return p.settings }

// MaxRerunsPerBatch bounds how many attempts beyond the first the queue
// starts for one batch whose checks were cancelled (Batch.Reruns), before it
// abandons the batch and builds another. Three rides out a lost
// runner or a run replaced in its concurrency group; checks still cancelled
// after that are cancelled by something a rerun does not fix.
const MaxRerunsPerBatch = 3

// The colours of the labels the queue creates, from GitHub's default label
// palette so they sit with a repository's own: green to go, red for the
// urgent one, yellow for the ones that only reorder, blue for a freeze.
const (
	queueLabelColour    = "0e8a16"
	hotfixLabelColour   = "b60205"
	priorityLabelColour = "fbca04"
	freezeLabelColour   = "1d76db"
)

// labelColour is the colour one of the queue's labels is created with.
func (s Settings) labelColour(label LabelName) string {
	switch {
	case label == s.HotfixLabel:
		return hotfixLabelColour
	case slices.Contains(s.PriorityLabels(), label):
		return priorityLabelColour
	case label == s.FreezeLabel:
		return freezeLabelColour
	}
	return queueLabelColour
}

// Reconciliation is one reconcile being planned. Two decisions depend on
// what a write did, so it is planned in steps:
//
//	r := planner.Begin(state, snapshot)
//	r.AdmitAndWithdraw()
//	for landing := r.NextLanding(); landing != nil; landing = r.NextLanding() {
//		r.RecordLanding(<did the base fast-forward?>)
//	}
//	r.PreemptForHotfix()
//	for build := r.NextBatch(); build != nil; build = r.NextBatch() {
//		r.RecordBatchBuilt(<what git built>)
//	}
//	plan := r.Finish()
//
// Actions accumulate in the order they must be performed, the step actions
// (FastForwardBase, BuildBatch) last in the list when their step returns.
type Reconciliation struct {
	settings  Settings
	ordering  Ordering
	formation Formation
	state     *State
	snapshot  *Snapshot
	actions   []Action
	events    []Event
	// baseHead is the base head as this reconcile leaves it.
	baseHead CommitSHA
	// departed are entries that left this reconcile, withdrawn, evicted or
	// landed by the reconcile before: their labels are only removed when
	// the actions run, so they must not be queued again from those same
	// labels.
	departed map[PullRequestNumber]bool
	// deleted are the branches this reconcile deletes.
	deleted map[BranchName]bool
	// advanced: the chain of batches has been walked to where it waits.
	advanced bool
	// building is the batch NextBatch asked to build, and why it holds
	// those entries.
	building    *BuildBatch
	buildingWhy string
	// heldLanes wait for more entries ([batching] wait); without lanes,
	// every entry is in no lane.
	heldLanes map[Lane]bool
	// formationStopped: a build failed, so no more are attempted.
	formationStopped bool
	landedAny        bool
	// retargeted are pull requests stacked on an entry that landed in this
	// reconcile, now pointed at the base, each with the entry that landed.
	retargeted map[PullRequestNumber]PullRequestNumber
	// derived is what this reconcile worked out from the snapshot alone.
	derived derived
	// landingThrough is the landing NextLanding asked for, until
	// RecordLanding records it: the batch the base fast-forwards to, last,
	// and every batch before it. Empty when no landing is pending.
	landingThrough []*Batch
	// above is who is stacked on each pull request of the snapshot; see
	// stackedAbove.
	above map[PullRequestNumber][]PullRequestNumber
}

// landingPending: NextLanding asked for a landing RecordLanding has not
// recorded yet.
func (r *Reconciliation) landingPending() bool { return len(r.landingThrough) > 0 }

// Begin plans a reconcile of a copy of the state.
func (p *Planner) Begin(state *State, snapshot *Snapshot) *Reconciliation {
	r := &Reconciliation{
		settings: p.settings, ordering: p.ordering, formation: p.formation,
		state: state.Clone(), snapshot: snapshot, baseHead: snapshot.BaseHead,
		departed: map[PullRequestNumber]bool{}, deleted: map[BranchName]bool{},
		retargeted: map[PullRequestNumber]PullRequestNumber{}, heldLanes: map[Lane]bool{},
	}
	// Missing labels are the configured names themselves, so they compare
	// exactly.
	for _, label := range snapshot.MissingLabels {
		r.act(CreateLabel{Label: label, Colour: p.settings.labelColour(label)})
	}
	return r
}

func (r *Reconciliation) act(actions ...Action) { r.actions = append(r.actions, actions...) }

func (r *Reconciliation) record(events ...Event) { r.events = append(r.events, events...) }

// Actions is every action planned so far, in order.
func (r *Reconciliation) Actions() []Action { return r.actions }

// --- 1. admit and withdraw ---------------------------------------------------

// ineligibility is why a pull request may not be an entry, or nil. The own
// checks of an entry that superseded them are not asked: cancelling a
// workflow run still runs its `if: always()` jobs, which then fail.
func (r *Reconciliation) ineligibility(pullRequest *PullRequest, entry *Entry) (DepartureReason, string) {
	if pullRequest.Draft {
		return WithdrawnDraft, ""
	}
	// One this reconcile retargets at the base (what it was stacked on
	// landed) targets the base once the plan is applied.
	if pullRequest.BaseBranch != r.settings.Base && r.retargeted[pullRequest.Number] == 0 {
		// A pull request stacked on a queued or landed entry is queued
		// behind it.
		parent, head := r.stackedOnHead(pullRequest)
		switch {
		case parent != 0 && head == "":
			return WithdrawnRetargeted, "it is stacked on " + parent.String() + ", which is not queued"
		case head == "":
			return WithdrawnRetargeted, "it targets " + string(pullRequest.BaseBranch)
		}
	}
	if pullRequest.OwnVerdict.Outcome == Failed && (entry == nil || !entry.OwnChecksSuperseded) {
		return EvictedOwnChecksFailed, pullRequest.OwnVerdict.DescribeFailure()
	}
	if broken := r.settings.BrokenAdmissionRule(pullRequest); broken != "" {
		return EvictedAdmissionRule, broken
	}
	return nil, ""
}

// AdmitAndWithdraw reconciles the entries with what their pull requests now
// say: withdraws or evicts the ones that changed, and queues newly labelled
// pull requests.
func (r *Reconciliation) AdmitAndWithdraw() {
	r.completeLandingsMade()
	labels := r.settings.QueueLabels()
	for _, number := range r.state.QueuedEntries() {
		entry := r.state.Entries[number]
		if entry == nil {
			continue // withdrawn with the entry it was stacked on
		}
		pullRequest := r.snapshot.PullRequests[number]
		var reason DepartureReason
		detail := ""
		switch {
		case pullRequest == nil || pullRequest.State != PullRequestOpen:
			reason = WithdrawnClosed
		case !pullRequest.HasLabel(labels...):
			reason = WithdrawnUnlabelled
		case pullRequest.Head != entry.QueuedHead:
			reason = WithdrawnNewPush
			detail = fmt.Sprintf("queued at %s, now at %s", entry.QueuedHead.Short(), pullRequest.Head.Short())
		default:
			reason, detail = r.ineligibility(pullRequest, entry)
		}
		if reason == nil {
			entry.Priority = r.settings.PriorityOf(pullRequest)
			continue
		}
		r.removeEntry(number, reason, detail)
	}
	for _, number := range r.inStackOrder(sortedNumbers(r.snapshot.PullRequests)) {
		pullRequest := r.snapshot.PullRequests[number]
		if r.state.Entries[number] != nil || r.departed[number] {
			continue
		}
		if pullRequest.State != PullRequestOpen || !pullRequest.HasLabel(labels...) {
			continue
		}
		if reason, detail := r.ineligibility(pullRequest, nil); reason != nil {
			r.record(EntryDeparted{Entry: number, Reason: reason, Detail: detail})
			r.announceDeparture(number, pullRequest.Head, nil, reason, detail)
			continue
		}
		r.state.Entries[number] = &Entry{
			PullRequest: number, QueuedHead: pullRequest.Head, QueuedAt: r.snapshot.Now,
			Priority: r.settings.PriorityOf(pullRequest),
		}
		r.admitStacked(r.state.Entries[number], pullRequest)
		r.record(EntryQueued{Entry: number})
	}
}

// completeLandingsMade completes the landings a reconcile made and then
// stopped before writing the state: the base holds their candidate commits.
//
// Before anything is withdrawn, because that reconcile may have got as far
// as taking the queue label off a landed pull request or closing it (and
// GitHub marks one landed by merge as merged the moment the base moves). An
// entry that landed is told so and closed, whatever its pull request says
// now; read as an entry that lost its label, it would be told it was
// removed and left open, and the entries stacked on it withdrawn with it.
func (r *Reconciliation) completeLandingsMade() {
	for len(r.state.Batches) > 0 && r.snapshot.LandedBatches[r.state.Batches[0].ID] {
		landed := r.state.Batches[0]
		r.completeLanding(landed)
		// Its pull requests may still be open and labelled, until the
		// actions run: they are not to be queued again.
		for _, number := range landed.Entries {
			r.departed[number] = true
		}
	}
	// The base head read this reconcile holds them, and may have moved on
	// since: what is built on the last of them is checked against it.
	r.baseHead = r.snapshot.BaseHead
}

func sortedNumbers[T any](items map[PullRequestNumber]T) []PullRequestNumber {
	numbers := make([]PullRequestNumber, 0, len(items))
	for number := range items {
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	return numbers
}

// removeEntry takes an entry out of the queue for a reason, abandoning the
// batch holding it (and every batch built on that one).
func (r *Reconciliation) removeEntry(number PullRequestNumber, reason DepartureReason, detail string) {
	if batch := r.state.BatchHolding(number); batch != nil {
		r.abandonFrom(slices.Index(r.state.Batches, batch), number.String()+" left the queue")
	}
	entry := r.state.Entries[number]
	delete(r.state.Entries, number)
	r.departed[number] = true
	kind := ExitWithdrawn
	if reason.Evicted() {
		kind = ExitEvicted
	}
	r.remember(Exit{PullRequest: number, Kind: kind, Reason: reason.Text(), QueuedAt: entry.QueuedAt})
	r.record(EntryDeparted{Entry: number, Reason: reason, Detail: detail})
	r.announceDeparture(number, entry.QueuedHead, entry.StatusComment, reason, detail)
	r.withdrawStackedOn(number)
}

// announceDeparture tells the pull request why it is not in the queue.
//
// Its queue labels come off unless it was withdrawn by removing them or by
// closing it: an evicted pull request must be labelled again on purpose.
func (r *Reconciliation) announceDeparture(number PullRequestNumber, head CommitSHA, comment *CommentID,
	reason DepartureReason, detail string,
) {
	r.act(WriteStatusComment{
		Entry: number, Comment: comment,
		Body: DepartedComment(reason, detail, r.settings.Base, r.settings.QueueLabel),
	})
	if pullRequest := r.snapshot.PullRequests[number]; pullRequest != nil && pullRequest.State == PullRequestOpen {
		if labels := pullRequest.LabelsAmong(r.settings.QueueLabels()...); len(labels) > 0 {
			r.act(RemoveLabels{Entry: number, Labels: labels})
		}
	}
	if head != "" {
		r.act(SetCommitStatus{
			Entry: number, Commit: head, State: StatusFailure,
			Description: CommitStatusDescription("Removed: " + reason.Text()),
		})
	}
}

// abandonFrom abandons the batch at index and every batch built on it. Their
// entries stay queued, to be batched again.
func (r *Reconciliation) abandonFrom(index int, why string) {
	abandoned := r.state.Batches[index:]
	r.state.Batches = slices.Clip(r.state.Batches[:index])
	for _, batch := range abandoned {
		r.record(BatchAbandoned{Batch: batch, Why: why})
		r.deleteBranch(batch.Branch, fmt.Sprintf("batch %d was abandoned", batch.ID))
	}
}

func (r *Reconciliation) deleteBranch(branch BranchName, why string) {
	if r.deleted[branch] {
		return
	}
	r.deleted[branch] = true
	r.act(DeleteBranch{Branch: branch, Why: why})
}

// --- 2. advance the chain of batches -----------------------------------------

// NextLanding walks the chain of batches from the front, bisecting a failed
// first batch, rerunning a cancelled attempt and abandoning batches whose
// batch base is gone, until the first batch either waits or has passed. A
// passed first batch is returned to land: the caller fast-forwards the base
// and says how that went with RecordLanding. Nil when nothing is to land.
func (r *Reconciliation) NextLanding() *FastForwardBase {
	if r.landingPending() {
		panic("NextLanding called before RecordLanding")
	}
	if !r.advanced && len(r.state.Batches) > 0 {
		if landing := r.advanceFirst(); landing != nil {
			return landing
		}
	}
	// What follows acts on the batches behind the first, which a freeze does
	// not stop testing.
	r.failFast()
	r.startSecondStages()
	r.advanced = true
	return nil
}

// advanceFirst checks the chain against the base head and acts on the first
// batch's verdict. It returns the landing to make, or nil when the first
// batch waits, was bisected, retried or abandoned, or the queue is frozen.
func (r *Reconciliation) advanceFirst() *FastForwardBase {
	first := r.state.Batches[0]
	if first.BatchBase != r.baseHead {
		r.abandonFrom(0, fmt.Sprintf("%s moved to %s outside the queue", r.settings.Base, r.baseHead.Short()))
		return nil
	}
	for index := 1; index < len(r.state.Batches); index++ {
		if r.state.Batches[index].BatchBase != r.state.Batches[index-1].Candidate {
			r.abandonFrom(index, "its batch base is no longer the batch before it")
			break
		}
	}
	verdict, judged := r.snapshot.BatchVerdicts[first.ID]
	switch {
	case !judged:
	case verdict.Outcome == Pending && len(verdict.Cancelled) > 0:
		r.rerunCancelled(first, verdict)
	case verdict.Outcome == Failed && r.retryFailed(first, verdict):
	case verdict.Outcome == Failed:
		switch stands, through := r.failureStands(0); {
		case through > 0:
			return r.landThrough(through, fmt.Sprintf("it failed, but batch %d, built on it, passed",
				r.state.Batches[through].ID))
		case stands:
			r.bisect(first, verdict)
		}
	case verdict.Outcome == Passed:
		return r.landThrough(0, "")
	case r.settings.OptimisticLanding:
		if through := r.passedBehind(0); through > 0 {
			return r.landThrough(through, fmt.Sprintf("it is still testing, but batch %d, built on it, passed",
				r.state.Batches[through].ID))
		}
	}
	return nil
}

// RecordLanding records whether the base fast-forwarded to the batch
// NextLanding returned. Protection may refuse; the batch then waits for the
// next reconcile, and nothing behind it lands first.
func (r *Reconciliation) RecordLanding(landed bool) {
	batches := r.landingThrough
	r.landingThrough = nil
	if len(batches) == 0 {
		panic("RecordLanding called without NextLanding")
	}
	if !landed {
		r.advanced = true
		return
	}
	for _, batch := range batches {
		r.completeLanding(batch)
	}
}

// landThrough asks to land the batch at index, and with it every batch
// before it: its candidate holds theirs. why says why the batches before it
// land without having passed themselves. Nil while the queue is frozen: the
// batch waits for the last freeze to end.
func (r *Reconciliation) landThrough(index int, why string) *FastForwardBase {
	through := r.state.Batches[index]
	if len(r.snapshot.Freezes) > 0 {
		r.record(LandingFrozen{Batch: through, Freezes: r.snapshot.Freezes})
		return nil
	}
	r.landingThrough = slices.Clone(r.state.Batches[:index+1])
	if index > 0 {
		r.record(BatchLandedThrough{Batches: r.landingThrough[:index], Through: through, Why: why})
	}
	action := FastForwardBase{Batch: through.ID, Candidate: through.Candidate}
	r.act(action)
	return &action
}

// passedBehind is the index of the first batch behind the one at index whose
// candidate passed, or 0 when none has.
func (r *Reconciliation) passedBehind(index int) int {
	for later := index + 1; later < len(r.state.Batches); later++ {
		if verdict, judged := r.snapshot.BatchVerdicts[r.state.Batches[later].ID]; judged && verdict.Outcome == Passed {
			return later
		}
	}
	return 0
}

// failureStands decides on a batch that failed past its retries. With
// [checks] pending_failure_depth, a batch within that many behind it that
// passed holds its changes and passed, so the failure was a flake: through
// is that batch's index, to land through it. While one of them is still
// testing, the failure waits; a cancelled one counts as failed. Otherwise
// it stands.
func (r *Reconciliation) failureStands(index int) (stands bool, through int) {
	for later := index + 1; later < len(r.state.Batches) && later <= index+r.settings.PendingFailureDepth; later++ {
		verdict, judged := r.snapshot.BatchVerdicts[r.state.Batches[later].ID]
		switch {
		case !judged || verdict.Outcome == Pending && len(verdict.Cancelled) == 0:
			return false, 0
		case verdict.Outcome == Passed:
			return false, later
		}
		// Failed, or cancelled: it will not pass while this batch fails, as
		// only the first batch's cancelled checks are rerun.
	}
	return true, 0
}

func (r *Reconciliation) completeLanding(batch *Batch) {
	// A batch that failed and landed through a later one failed on a flake:
	// its changes passed in the later batch. The checks it retried before
	// that are recorded with it, as a batch's flakes are recorded once.
	if verdict := r.snapshot.BatchVerdicts[batch.ID]; verdict.Outcome == Failed {
		flaky := slices.Clone(batch.FlakyCandidates)
		for _, name := range verdict.Failed {
			if !slices.Contains(flaky, name) {
				flaky = append(flaky, name)
			}
		}
		r.recordFlake(batch, flaky)
	}
	r.state.Batches = slices.DeleteFunc(r.state.Batches, func(b *Batch) bool { return b == batch })
	r.baseHead = batch.Candidate
	r.landedAny = true
	r.adaptAfterLanding()
	r.record(BatchLanded{Batch: batch})
	r.recordFlakes(batch)
	repository := r.snapshot.Repository
	landedHeads := map[PullRequestNumber]CommitSHA{}
	for _, number := range batch.Entries {
		var comment *CommentID
		var head CommitSHA
		if entry := r.state.Entries[number]; entry != nil {
			comment, head = entry.StatusComment, entry.QueuedHead
			landedHeads[number] = head
			delete(r.state.Entries, number)
			r.rememberLanded(number, head)
			r.remember(Exit{PullRequest: number, Kind: ExitLanded, QueuedAt: entry.QueuedAt,
				Batch: batch.ID, BatchSize: len(batch.Entries), TestedSince: batch.CreatedAt})
		}
		landed := LandedComment(batch, number, repository, r.settings.Base)
		if r.settings.landingStyle() == MergeLanding {
			landed = MergedComment(batch, number, repository, r.settings.Base)
		}
		r.act(WriteStatusComment{Entry: number, Comment: comment, Body: landed})
		if head != "" {
			r.act(SetCommitStatus{
				Entry: number, Commit: head, State: StatusSuccess,
				Description: fmt.Sprintf("Landed in batch %d", batch.ID),
			})
		}
		if pullRequest := r.snapshot.PullRequests[number]; pullRequest != nil {
			if labels := pullRequest.LabelsAmong(r.settings.QueueLabels()...); len(labels) > 0 {
				r.act(RemoveLabels{Entry: number, Labels: labels})
			}
		}
		// A merged entry's head is on the base, so GitHub marks the pull
		// request merged itself; a squashed one is closed.
		if r.settings.landingStyle() == SquashLanding {
			r.act(ClosePullRequest{Entry: number})
		}
		r.retargetStackedOn(batch, number)
	}
	// Only once every entry is closed or retargeted, so that none stacked
	// in the same batch still targets a head branch being deleted. A branch
	// pushed to since the landing (one a stopped reconcile made and this one
	// completes) holds a commit that did not land, and is kept.
	for _, number := range batch.Entries {
		pullRequest := r.snapshot.PullRequests[number]
		if pullRequest != nil && r.settings.DeleteHeadBranch && pullRequest.HeadRepository == repository &&
			pullRequest.HeadBranch != r.settings.Base && pullRequest.Head == landedHeads[number] {
			r.act(DeleteHeadBranch{Entry: number, Branch: pullRequest.HeadBranch})
		}
	}
	r.deleteBranch(batch.Branch, fmt.Sprintf("batch %d landed", batch.ID))
}

// bisect abandons a failed batch. Each of its entries is retested in a batch
// of at most half its size; an entry that failed alone is evicted.
func (r *Reconciliation) bisect(batch *Batch, verdict Verdict) {
	detail := verdict.DescribeFailure()
	why := detail
	if why == "" {
		why = "failed"
	}
	r.abandonFrom(slices.Index(r.state.Batches, batch), fmt.Sprintf("batch %d %s", batch.ID, why))
	if len(batch.Entries) == 1 {
		if r.state.Entries[batch.Entries[0]] != nil {
			r.removeEntry(batch.Entries[0], EvictedFailedAlone, detail)
		}
		return
	}
	r.adaptAfterFailure(len(batch.Entries))
	half := (len(batch.Entries) + 1) / 2
	for _, number := range batch.Entries {
		if entry := r.state.Entries[number]; entry != nil && (entry.SizeLimit == nil || *entry.SizeLimit > half) {
			limit := half
			entry.SizeLimit = &limit
		}
	}
}

// rerunCancelled starts a new attempt of a batch whose required checks were
// cancelled: a cancelled check judged nothing, and nothing else would rerun
// it, so the batch would wait for ever. A check the queue cannot rerun (not
// from Actions), or a batch past MaxRerunsPerBatch, is abandoned instead,
// and its entries batched again. A cancelled check whose workflow run is
// still going waits for it to complete, as GitHub refuses to rerun it
// before; one whose rerun GitHub accepted waits for that rerun's checks.
//
// Only the first batch is rerun. A cancelled batch behind it waits to be
// first: checks are most often cancelled by a concurrency group shared with
// the batch ahead, where rerunning the later batch would cancel the earlier
// one in turn, and a rerun there would spend CI on a batch that is
// abandoned if the one ahead fails.
func (r *Reconciliation) rerunCancelled(batch *Batch, verdict Verdict) {
	rerun, fromActions := r.rerunOf(verdict, verdict.Cancelled, batch.RerunChecks)
	switch {
	case !fromActions || rerun.wanted() && batch.Reruns >= MaxRerunsPerBatch:
		r.abandonFrom(slices.Index(r.state.Batches, batch),
			fmt.Sprintf("batch %d: %s was cancelled", batch.ID, joinNames(verdict.Cancelled)))
		return
	case !rerun.ready():
		return
	}
	batch.Reruns++
	batch.RerunChecks = appendNew(batch.RerunChecks, rerun.checkRuns...)
	r.startAttempt(batch, rerun, false)
}

// retryFailed reruns a failed batch's failed checks, in case they are
// flaky, while it has [checks] retries left and they ran on Actions. It
// reports whether the batch is being retried: by a retry it starts now, by
// one GitHub accepted before whose checks it has not shown yet, which
// costs no retry, or by one that waits for a failed check's workflow run to
// complete, as GitHub refuses to rerun it before. If not, the failure
// stands.
func (r *Reconciliation) retryFailed(batch *Batch, verdict Verdict) bool {
	rerun, fromActions := r.rerunOf(verdict, verdict.Failed, batch.RetriedChecks)
	switch {
	case !fromActions:
		return false
	case !rerun.wanted():
		return true
	case batch.Retries >= r.settings.FailedCheckRetries:
		return false
	case !rerun.ready():
		return true
	}
	batch.Retries++
	batch.RetriedChecks = appendNew(batch.RetriedChecks, rerun.checkRuns...)
	for _, name := range rerun.checks {
		if !slices.Contains(batch.FlakyCandidates, name) {
			batch.FlakyCandidates = append(batch.FlakyCandidates, name)
		}
	}
	r.startAttempt(batch, rerun, true)
	return true
}

// rerun is what a new attempt of a batch reruns: the checks, their newest
// check runs, and the workflow runs those are jobs of, each once. going is
// set when a check it needs, not rerun yet, is a job of a workflow run that
// has not completed, which GitHub refuses to rerun: the attempt waits for
// it.
type rerun struct {
	checks       []CheckName
	checkRuns    []CheckRunID
	workflowRuns []WorkflowRunID
	going        bool
}

// wanted reports whether a new attempt is needed, now or once the workflow
// runs going complete.
func (r rerun) wanted() bool { return len(r.checks) > 0 || r.going }

// ready reports whether the attempt can start now.
func (r rerun) ready() bool { return len(r.checks) > 0 && !r.going }

// rerunOf is the rerun of the named checks of a verdict. A check whose
// workflow run is going is left out: if its check run is among the ones
// already rerun, that is the rerun GitHub accepted, whose checks it has
// not shown yet; if not, the run has not completed, and the rerun waits
// for it. A check run already rerun whose workflow run completed is rerun
// again: GitHub refused the rerun, or never started it. fromActions is
// false when one of the checks did not run on Actions, so the queue cannot
// rerun it.
func (r *Reconciliation) rerunOf(verdict Verdict, names []CheckName, alreadyRerun []CheckRunID) (rerun, bool) {
	var out rerun
	for _, name := range names {
		check := verdict.Newest[name]
		workflowRun := WorkflowRunOf(check)
		if workflowRun == 0 {
			return rerun{}, false
		}
		if r.snapshot.WorkflowRunsGoing[workflowRun] {
			out.going = out.going || !slices.Contains(alreadyRerun, check.CheckRun)
			continue
		}
		out.checks = append(out.checks, name)
		out.checkRuns = append(out.checkRuns, check.CheckRun)
		if !slices.Contains(out.workflowRuns, workflowRun) {
			out.workflowRuns = append(out.workflowRuns, workflowRun)
		}
	}
	return out, true
}

// appendNew appends the check runs not already in checkRuns.
func appendNew(checkRuns []CheckRunID, more ...CheckRunID) []CheckRunID {
	for _, checkRun := range more {
		if !slices.Contains(checkRuns, checkRun) {
			checkRuns = append(checkRuns, checkRun)
		}
	}
	return checkRuns
}

// startAttempt records the batch's new attempt, already counted, and reruns
// its workflow runs.
func (r *Reconciliation) startAttempt(batch *Batch, rerun rerun, retry bool) {
	r.record(AttemptStarted{Batch: batch, Attempt: batch.Attempt(), Checks: rerun.checks, Retry: retry})
	for _, workflowRun := range rerun.workflowRuns {
		r.act(RerunFailedJobs{Batch: batch.ID, Attempt: batch.Attempt(), WorkflowRun: workflowRun})
	}
}

// recordFlakes records the checks a landed batch retried as flaky: they
// failed, and passed when rerun.
func (r *Reconciliation) recordFlakes(batch *Batch) {
	r.recordFlake(batch, batch.FlakyCandidates)
}

// recordFlake records checks that failed on a batch that then landed.
func (r *Reconciliation) recordFlake(batch *Batch, checks []CheckName) {
	if len(checks) == 0 || slices.ContainsFunc(r.state.Flakes, func(flake Flake) bool { return flake.Batch == batch.ID }) {
		return
	}
	r.record(FlakeRecorded{Batch: batch, Checks: checks})
	for _, name := range checks {
		r.state.Flakes = append(r.state.Flakes, Flake{Check: name, Batch: batch.ID, Entries: batch.Entries, At: r.snapshot.Now})
	}
	r.state.Flakes = trimOldest(r.state.Flakes, func(flake Flake) string { return flake.At },
		r.snapshot.Now, retention{floor: minFlakes, limit: MaxFlakes, window: AnalyticsWindow})
}

// failFast acts on a failed batch behind the first without waiting for the
// batches ahead of it: past its retries, a batch of several entries is
// bisected now, with every batch built on it, so no more CI is spent on
// them. A single entry waits to be first before it is evicted: the batches
// ahead of it may be what failed it, and may yet be abandoned.
func (r *Reconciliation) failFast() {
	for index := 1; index < len(r.state.Batches); index++ {
		batch := r.state.Batches[index]
		verdict, judged := r.snapshot.BatchVerdicts[batch.ID]
		if !judged || verdict.Outcome != Failed || r.retryFailed(batch, verdict) || len(batch.Entries) < 2 {
			continue
		}
		if stands, _ := r.failureStands(index); !stands {
			continue
		}
		r.bisect(batch, verdict)
		return
	}
}

// startSecondStages dispatches the second-stage workflows on each batch
// whose other required checks all passed, once: the second stage is only
// spent on batches the first could not fail.
func (r *Reconciliation) startSecondStages() {
	if len(r.settings.SecondStageWorkflows) == 0 {
		return
	}
	for _, batch := range r.state.Batches {
		verdict, judged := r.snapshot.BatchVerdicts[batch.ID]
		if batch.SecondStage || !judged || verdict.Outcome != Pending || len(verdict.Cancelled) > 0 {
			continue
		}
		if slices.ContainsFunc(verdict.Pending, func(name CheckName) bool {
			return !slices.Contains(r.settings.SecondStageChecks, name)
		}) {
			continue
		}
		batch.SecondStage = true
		r.record(SecondStageStarted{Batch: batch, Workflows: r.settings.SecondStageWorkflows})
		for _, workflow := range r.settings.SecondStageWorkflows {
			r.act(DispatchWorkflow{Workflow: workflow, Ref: batch.Branch})
		}
	}
}

// --- 3. form batches ---------------------------------------------------------

// readyEntries are the queued entries not in a batch whose own checks
// passed (or, unless [batching] own_checks awaits them, have not failed), in
// serving order.
func (r *Reconciliation) readyEntries() []*Entry {
	holding := r.state.batchesByEntry()
	var ready []*Entry
	for _, entry := range r.ordering.Order(r.unbatchedEntries(holding)) {
		if pullRequest := r.snapshot.PullRequests[entry.PullRequest]; pullRequest != nil &&
			(pullRequest.OwnVerdict.Outcome == Passed || !r.settings.awaitsOwnChecks()) {
			ready = append(ready, entry)
		}
	}
	return r.inStackOrderReady(ready, holding)
}

// unbatchedEntries are the entries no batch holds, holding being the batch
// holding each of the others.
func (r *Reconciliation) unbatchedEntries(holding map[PullRequestNumber]*Batch) []*Entry {
	var entries []*Entry
	for _, number := range r.state.QueuedEntries() {
		if holding[number] == nil {
			entries = append(entries, r.state.Entries[number])
		}
	}
	return entries
}

// PreemptForHotfix makes room for a waiting hotfix by abandoning the first
// batch that carries none, and every batch after it.
//
// Off by default ([queue] hotfix_preempts): an abandoned batch throws away
// the CI it already ran, and the hotfix is first in line for the next batch
// either way.
func (r *Reconciliation) PreemptForHotfix() {
	if !r.settings.HotfixPreempts || len(r.state.Batches) == 0 {
		return
	}
	waiting := slices.ContainsFunc(r.readyEntries(), func(entry *Entry) bool { return entry.Priority >= UrgentPriority })
	if !waiting {
		return
	}
	for index, batch := range r.state.Batches {
		carries := slices.ContainsFunc(batch.Entries, func(number PullRequestNumber) bool {
			entry := r.state.Entries[number]
			return entry != nil && entry.Priority >= UrgentPriority
		})
		if !carries {
			r.abandonFrom(index, "a hotfix is waiting")
			return
		}
	}
}

// BatchCandidate is one entry offered to a batch build.
type BatchCandidate struct {
	Entry      PullRequestNumber
	Head       CommitSHA
	HeadBranch BranchName
	Title      string
	Body       string
	// StackedOn is the head of the entry it is stacked on, if any: its
	// change is what Head adds to that.
	StackedOn CommitSHA
}

// BuildBatch builds a batch: each candidate's change is applied, in order,
// onto the batch base in its landing style, and the result is pushed to the
// batch branch. A
// candidate that conflicts, changes workflows or has no changes is left out.
type BuildBatch struct {
	Batch     BatchID
	Branch    BranchName
	BatchBase CommitSHA
	// BaseHead is the base head the batch base descends from: the batch
	// base itself, unless batches ahead are still testing. It lets a
	// conflict say whether it is with the base branch or with them.
	BaseHead   CommitSHA
	Style      LandingStyle
	Candidates []BatchCandidate
}

// Describe implements Action.
func (a BuildBatch) Describe() string {
	entries := make([]PullRequestNumber, len(a.Candidates))
	for i, candidate := range a.Candidates {
		entries[i] = candidate.Entry
	}
	return fmt.Sprintf("build batch %d on %s from %s and push it to %s",
		a.Batch, a.BatchBase.Short(), Numbers(entries), a.Branch)
}

// LeftOut is why a candidate was left out of a batch build: an eviction, or
// a withdrawal when its head moved since it was queued.
type LeftOut struct {
	Reason DepartureReason
	Detail string
}

// BuildOutcome is what a batch build produced.
type BuildOutcome struct {
	// Candidate is the batch's candidate commit, the last entry commit.
	Candidate CommitSHA
	// Applied is the entries that applied, in order, and EntryCommits their
	// commits.
	Applied      []PullRequestNumber
	EntryCommits map[PullRequestNumber]CommitSHA
	LeftOut      map[PullRequestNumber]LeftOut
}

// NextBatch is the next batch to build, or nil when every batch slot is
// taken or no entry is ready. The caller builds and pushes it and reports
// with RecordBatchBuilt or RecordBuildFailed.
func (r *Reconciliation) NextBatch() *BuildBatch {
	if r.building != nil {
		panic("NextBatch called before the last build was recorded")
	}
	if r.formationStopped || len(r.state.Batches) >= r.snapshot.Capacity {
		return nil
	}
	var composition Composition
	for {
		ready := r.notHeld(r.readyEntries())
		if len(ready) == 0 {
			return nil
		}
		lane := r.laneOf(ready[0])
		ready = r.inLane(ready, lane)
		composition = r.compose(ready)
		until, hold := r.holdForMore(composition, ready)
		if !hold {
			break
		}
		r.heldLanes[lane] = true
		r.record(BatchHeld{Entries: entryNumbers(composition.Entries), Until: until})
	}
	chosen := composition.Entries
	batchBase := r.baseHead
	if len(r.state.Batches) > 0 {
		batchBase = r.state.Batches[len(r.state.Batches)-1].Candidate
	}
	id := r.nextBatchID()
	build := BuildBatch{
		Batch: id, Branch: r.settings.BatchBranch(id), BatchBase: batchBase, BaseHead: r.baseHead,
		Style: r.settings.landingStyle(),
	}
	for _, entry := range chosen {
		pullRequest := r.snapshot.PullRequests[entry.PullRequest]
		build.Candidates = append(build.Candidates, BatchCandidate{
			Entry: entry.PullRequest, Head: entry.QueuedHead, HeadBranch: pullRequest.HeadBranch,
			Title: pullRequest.Title, Body: pullRequest.Body, StackedOn: entry.StackedOnHead,
		})
	}
	r.building, r.buildingWhy = &build, composition.Why
	r.act(build)
	return &build
}

// nextBatchID takes the next batch number, passing over any whose branch
// exists: a reconcile that stopped before writing the state left it, perhaps
// with its pull request open. A build pushed over that branch would be a new
// commit on an open pull request, pushed by the workflow token, and GitHub
// holds the checks of one until someone approves them. The branch left is
// deleted as an orphan, which closes its pull request.
func (r *Reconciliation) nextBatchID() BatchID {
	id := r.state.NextBatchID
	for slices.Contains(r.snapshot.BatchBranches, r.settings.BatchBranch(id)) {
		id++
	}
	r.state.NextBatchID = id + 1
	return id
}

// RecordBatchBuilt records what the build NextBatch asked for produced:
// candidates left out are evicted, and the rest form the batch.
func (r *Reconciliation) RecordBatchBuilt(outcome BuildOutcome) {
	build := r.building
	r.building = nil
	if build == nil {
		panic("RecordBatchBuilt called without NextBatch")
	}
	for _, number := range sortedNumbers(outcome.LeftOut) {
		if r.state.Entries[number] != nil {
			leftOut := outcome.LeftOut[number]
			r.removeEntry(number, leftOut.Reason, leftOut.Detail)
		}
	}
	if len(outcome.Applied) == 0 {
		return
	}
	// An entry stacked on one left out departed with it, yet its own change
	// may have applied without the one below. The candidate then holds a
	// change no entry of the batch stands for, and landing it would land a
	// pull request the queue withdrew: the build forms no batch, and the
	// entries still queued are built again without it.
	if departed := slices.DeleteFunc(slices.Clone(outcome.Applied), func(number PullRequestNumber) bool {
		return r.state.Entries[number] != nil
	}); len(departed) > 0 {
		r.deleteBranch(build.Branch, fmt.Sprintf("batch %d was built with %s, which left the queue with the one it is stacked on",
			build.Batch, Numbers(departed)))
		return
	}
	batch := &Batch{
		ID: build.Batch, Branch: build.Branch, BatchBase: build.BatchBase, Candidate: outcome.Candidate,
		Entries: slices.Clone(outcome.Applied), EntryCommits: map[PullRequestNumber]CommitSHA{}, CreatedAt: r.snapshot.Now,
		Why: r.buildingWhy,
	}
	for _, number := range batch.Entries {
		batch.EntryCommits[number] = outcome.EntryCommits[number]
	}
	r.state.Batches = append(r.state.Batches, batch)
	r.record(BatchFormed{Batch: batch})
	if r.settings.OwnChecks == OwnChecksSupersede {
		for _, number := range batch.Entries {
			entry := r.state.Entries[number]
			if r.snapshot.PullRequests[number].OwnVerdict.Outcome != Passed && !entry.OwnChecksSuperseded {
				r.act(CancelOwnChecks{Entry: number, Head: entry.QueuedHead})
			}
			entry.OwnChecksSuperseded = true
		}
	}
}

// RecordBuildFailed records that the build NextBatch asked for could not be
// made or pushed. Its entries stay queued for the next reconcile, and no
// further batch is formed in this one.
func (r *Reconciliation) RecordBuildFailed() {
	if r.building == nil {
		panic("RecordBuildFailed called without NextBatch")
	}
	r.building = nil
	r.formationStopped = true
}

// --- 4. report ---------------------------------------------------------------

// servingOrder is batched entries first, in chain order, then the rest in
// serving order.
func servingOrder(state *State, ordering Ordering) []PullRequestNumber {
	var order []PullRequestNumber
	for _, batch := range state.Batches {
		order = append(order, batch.Entries...)
	}
	holding := state.batchesByEntry()
	var unbatched []*Entry
	for _, number := range state.QueuedEntries() {
		if holding[number] == nil {
			unbatched = append(unbatched, state.Entries[number])
		}
	}
	for _, entry := range ordering.Order(unbatched) {
		order = append(order, entry.PullRequest)
	}
	return order
}

// viewOf is where one entry stands: at position, from 1, of the total in
// serving order.
func viewOf(settings Settings, state *State, snapshot *Snapshot, position, total int,
	number PullRequestNumber,
) EntryView {
	view := EntryView{Position: position, Total: total, Freezes: snapshot.Freezes,
		Base: settings.Base, Style: settings.landingStyle()}
	if pullRequest := snapshot.PullRequests[number]; pullRequest != nil {
		view.QueueLabels = pullRequest.LabelsAmong(settings.QueueLabels()...)
	}
	if batch := state.BatchHolding(number); batch != nil {
		progress := "starting checks"
		if verdict, judged := snapshot.BatchVerdicts[batch.ID]; judged {
			progress = verdict.Describe()
			view.CILink = verdict.FirstLink()
		}
		view.Batch = batch
		view.Summary = fmt.Sprintf("Testing in batch %d (%s)", batch.ID, progress)
		return view
	}
	own := snapshot.PullRequests[number].OwnVerdict
	if own.Outcome == Passed || !settings.awaitsOwnChecks() {
		view.Summary = fmt.Sprintf("Queued, position %d of %d", view.Position, view.Total)
		return view
	}
	view.OwnChecksPending = true
	view.Summary = fmt.Sprintf("Queued, position %d of %d; this PR's own checks are %s",
		view.Position, view.Total, own.Describe())
	return view
}

// ViewEntry is where one entry stands, from a state and a snapshot holding
// at least its pull request and its batch's verdict; false if it is not
// queued.
func (p *Planner) ViewEntry(state *State, snapshot *Snapshot, number PullRequestNumber) (EntryView, bool) {
	order := servingOrder(state, p.ordering)
	index := slices.Index(order, number)
	if index < 0 || snapshot.PullRequests[number] == nil {
		return EntryView{}, false
	}
	return viewOf(p.settings, state, snapshot, index+1, len(order), number), true
}

// Finish plans the reporting that follows: batch pull requests to open,
// auto-merge to turn off, status comments and commit statuses whose text
// changed, orphan batch branches to delete and workflows to dispatch. It
// returns the whole plan.
func (r *Reconciliation) Finish() Plan {
	if r.landingPending() || r.building != nil {
		panic("Finish called with a step unrecorded")
	}
	for _, batch := range r.state.Batches {
		if !r.snapshot.OpenBatchPullRequests[batch.Branch] {
			r.act(OpenBatchPullRequest{
				Batch: batch.ID, Branch: batch.Branch, Title: fmt.Sprintf("Merge queue batch %d", batch.ID),
				Body: batchPullRequestBody(batch, r.settings.Base),
			})
		}
	}
	// GitHub's auto-merge would merge a queued pull request by itself the
	// moment it is mergeable, racing its batch. The queue owns it now.
	for _, number := range r.state.QueuedEntries() {
		if pullRequest := r.snapshot.PullRequests[number]; pullRequest.AutoMerge {
			r.act(DisableAutoMerge{Entry: number, NodeID: pullRequest.NodeID})
		}
	}
	if r.landedAny && !r.settings.LandingStartsWorkflows {
		for _, workflow := range r.settings.AfterLandingWorkflows {
			r.act(DispatchWorkflow{Workflow: workflow, Ref: r.settings.Base})
		}
	}
	r.noticeFreezes()
	r.writeDashboard()
	order := servingOrder(r.state, r.ordering)
	positions := make(map[PullRequestNumber]int, len(order))
	for index, number := range order {
		positions[number] = index + 1
	}
	for _, number := range r.state.QueuedEntries() {
		entry := r.state.Entries[number]
		view := viewOf(r.settings, r.state, r.snapshot, positions[number], len(order), number)
		body := QueuedComment(view, r.snapshot.Repository, r.settings.QueueLabel)
		digest := StatusDigest(body)
		if digest == entry.StatusDigest {
			continue
		}
		r.act(WriteStatusComment{Entry: number, Comment: entry.StatusComment, Body: body, Digest: digest})
		r.act(SetCommitStatus{
			Entry: number, Commit: entry.QueuedHead, State: StatusPending,
			Description: CommitStatusDescription(view.Summary),
		})
		entry.StatusDigest = digest
	}
	owned := map[BranchName]bool{}
	for _, batch := range r.state.Batches {
		owned[batch.Branch] = true
	}
	for _, branch := range r.snapshot.BatchBranches {
		if !owned[branch] {
			r.deleteBranch(branch, "no batch in the state owns it")
		}
	}
	return Plan{Actions: r.actions, Events: r.events, State: r.state}
}

func batchPullRequestBody(batch *Batch, base BranchName) string {
	listed := make([]string, len(batch.Entries))
	for i, number := range batch.Entries {
		listed[i] = fmt.Sprintf("- %s: `%s`", number, batch.EntryCommits[number].Short())
	}
	body := "Built by the merge queue (https://github.com/kensac/merge-queue). One commit per pull " +
		"request, landed on " + string(base) + " by fast-forward once the required checks pass here:\n\n" +
		strings.Join(listed, "\n") + "\n"
	if batch.Why != "" {
		body += "\nWhy these pull requests: " + batch.Why + ".\n"
	}
	return body
}

func entryNumbers(entries []*Entry) []PullRequestNumber {
	numbers := make([]PullRequestNumber, len(entries))
	for i, entry := range entries {
		numbers[i] = entry.PullRequest
	}
	return numbers
}
