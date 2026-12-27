// Package executor runs reconciles: it reads the State and a Snapshot
// through its ports, has the domain plan, and applies the planned actions
// through the ports.
//
// Every action is idempotent and the State is written last, so a reconcile
// that stops part way leaves nothing the next cannot finish:
//
//   - a batch branch pushed but never recorded is an orphan, and is deleted;
//   - the base fast-forwarded but the State not written: the next reconcile
//     sees the base already contains the first batch's candidate commit and
//     completes the landing;
//   - status comments are found again by their marker and edited, not
//     duplicated.
//
// In a dry run every write is logged instead of made, batches are still built
// in a local worktree (so conflicts show in the plan), and nothing is saved.
package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Executor runs reconciles for one queue.
type Executor struct {
	Planner *domain.Planner
	GitHub  GitHub
	Git     Git
	Store   Store
	Clock   Clock
	// Lanes runs [lanes] command; nil when none is configured.
	Lanes Lanes
	// Notifier sends [notify]'s messages; nil when none is configured.
	Notifier Notifier
	DryRun   bool
	// MayLand: this executor may fast-forward the base. Only on Actions,
	// with the workflow token, which cannot bypass protection; a person's
	// token may be an admin's.
	MayLand bool
	// CanOpenPullRequests: batch pull requests can be opened with a token
	// whose events start workflows (MERGE_QUEUE_TOKEN, or a person's token).
	CanOpenPullRequests bool

	// judged is the outcome the last reconcile judged each batch's
	// candidate commit to have, for the watch to wait for a change from.
	// Each reconcile clears it first, so it is always the last reconcile's:
	// nil (that reconcile failed before judging, or none ran) makes the
	// watch wait for a change from pending.
	judged map[domain.CommitSHA]domain.Outcome
	// commandLanes are [lanes] command's answers for the pull requests of
	// the last snapshot, kept so that a watch runs the command once for a
	// pull request, not once every reconcile.
	commandLanes map[domain.PullRequestNumber]commandLanesAnswer
}

// commandLanesAnswer is what [lanes] command printed for a pull request,
// with what the pull request was when it was asked.
type commandLanesAnswer struct {
	head         domain.CommitSHA
	changedFiles []string
	lanes        []string
}

// answers reports whether the answer still holds for the pull request. The
// command is given the changed files, which change without the head moving
// when the pull request is retargeted, so both are compared.
func (a commandLanesAnswer) answers(pullRequest *domain.PullRequest) bool {
	return a.head == pullRequest.Head && slices.Equal(a.changedFiles, pullRequest.ChangedFiles)
}

// Report is what one reconcile did, for the log and the job summary.
type Report struct {
	Requirements   []domain.CheckName
	Capacity       int
	CapacityReason string
	// Events are what happened to the queue, in the domain's words.
	Events []string
	// Writes are the actions applied (or, in a dry run, that would be).
	Writes []string
	Errors []string
	// Warnings went wrong without failing the reconcile.
	Warnings []string
	// AwaitingPullRequest are batch branches whose batch pull request a
	// person must open, for want of a token that can.
	AwaitingPullRequest []domain.BranchName
	// Analytics sums up the queue's recent history, in Markdown.
	Analytics string
}

func (e *Executor) settings() domain.Settings { return e.Planner.Settings() }

// ReadSnapshot reads what a reconcile of the state works with. The reads
// are independent but for the pull requests, judged against the required
// checks, and the landed batches, found from the base head, so they are
// made at once: every second here is a second between a check finishing and
// the batch landing.
func (e *Executor) ReadSnapshot(ctx context.Context, state *domain.State) (*domain.Snapshot, error) {
	settings := e.settings()
	snapshot := &domain.Snapshot{
		Repository: e.GitHub.Repository(), Now: domain.Timestamp(e.Clock.Now()),
		OpenBatchPullRequests: map[domain.BranchName]bool{},
		BatchPullRequests:     map[domain.BranchName]domain.PullRequestNumber{},
	}
	labels := append(append(settings.QueueLabels(), settings.FreezeLabel), settings.PriorityLabels()...)
	if settings.Dashboard {
		labels = append(labels, settings.DashboardLabel)
	}
	named := state.QueuedEntries()
	for _, batch := range state.Batches {
		named = append(named, batch.Entries...)
	}
	reads, ctx := readsWithin(ctx)
	defer reads.stop()
	batchChecks := e.readBatchChecks(ctx, reads, state.Batches)
	reads.do(func() (err error) {
		snapshot.MissingLabels, err = e.GitHub.MissingLabels(ctx, labels)
		return err
	})
	reads.do(func() (err error) {
		if snapshot.Requirements, err = e.GitHub.CheckRequirements(ctx); err != nil {
			return err
		}
		slog.Info("check requirements", "base", settings.Base, "checks", domain.RequirementNames(snapshot.Requirements))
		snapshot.PullRequests, err = e.GitHub.PullRequests(ctx, named, settings.OwnRequirements(snapshot.Requirements))
		return err
	})
	reads.do(func() (err error) {
		snapshot.BaseHead, err = e.GitHub.BranchHead(ctx, settings.Base)
		return err
	})
	reads.do(func() (err error) {
		snapshot.Freezes, err = e.GitHub.Freezes(ctx, settings.FreezeLabel)
		return err
	})
	reads.do(func() error { return e.readBatchPullRequests(ctx, snapshot) })
	reads.do(func() (err error) {
		snapshot.Capacity, snapshot.CapacityReason, err = e.GitHub.Capacity(ctx)
		return err
	})
	if err := reads.wait(); err != nil {
		return nil, err
	}
	slog.Info("capacity", "batches", snapshot.Capacity, "reason", snapshot.CapacityReason)
	if err := e.readCommandLanes(ctx, snapshot); err != nil {
		return nil, err
	}
	var err error
	if snapshot.BatchVerdicts, err = judgeBatches(state.Batches, batchChecks, snapshot.Requirements); err != nil {
		return nil, err
	}
	if snapshot.WorkflowRunsGoing, err = e.workflowRunsGoing(ctx, state, snapshot); err != nil {
		return nil, err
	}
	if snapshot.LandedBatches, err = e.landedBatches(ctx, state.Batches, snapshot.BaseHead); err != nil {
		return nil, err
	}
	return snapshot, nil
}

// readBatchChecks has reads read the checks on each batch's candidate
// commit. The checks, in the batches' order, are there once reads has
// waited.
func (e *Executor) readBatchChecks(ctx context.Context, reads *reads, batches []*domain.Batch) [][]domain.Check {
	checks := make([][]domain.Check, len(batches))
	for i, batch := range batches {
		reads.do(func() (err error) {
			checks[i], err = e.GitHub.ChecksOn(ctx, batch.Candidate)
			return err
		})
	}
	return checks
}

// judgeBatches judges each batch's checks, in the batches' order, against
// the requirements.
func judgeBatches(batches []*domain.Batch, checks [][]domain.Check, requirements []domain.CheckRequirement,
) (map[domain.BatchID]domain.Verdict, error) {
	verdicts := make(map[domain.BatchID]domain.Verdict, len(batches))
	for i, batch := range batches {
		verdict, err := domain.Judge(checks[i], requirements)
		if err != nil {
			return nil, err
		}
		verdicts[batch.ID] = verdict
	}
	return verdicts, nil
}

// landedBatches are the batches the base already contains, as after a
// landing whose reconcile stopped before writing the State. A landing
// through a later batch lands every batch before it, so they are the first
// batches up to one the base does not contain; none while the base is where
// the first batch was built.
func (e *Executor) landedBatches(ctx context.Context, batches []*domain.Batch, baseHead domain.CommitSHA,
) (map[domain.BatchID]bool, error) {
	landed := map[domain.BatchID]bool{}
	if len(batches) == 0 || baseHead == batches[0].BatchBase {
		return landed, nil
	}
	for _, batch := range batches {
		contained := baseHead == batch.Candidate
		if !contained {
			var err error
			if contained, err = e.GitHub.Contains(ctx, batch.Candidate, baseHead); err != nil {
				return nil, err
			}
		}
		if !contained {
			break
		}
		landed[batch.ID] = true
	}
	return landed, nil
}

// readCommandLanes names the lanes of the snapshot's open pull requests with
// [lanes] command, when one is configured. The command is the user's own and
// may take up to its timeout, so an answer is kept for as long as the pull
// request is what it was when asked: the command runs in the workflow's
// checkout of the base, which does not change while this process lives, so
// the same pull request gets the same answer. The runs are made one after
// another, in the order of the pull requests' numbers: a monorepo's tool may
// lock or write to the checkout. Answers for pull requests no longer in the
// snapshot are dropped, and a run that fails is never kept.
func (e *Executor) readCommandLanes(ctx context.Context, snapshot *domain.Snapshot) error {
	if e.settings().LaneCommand == "" || e.Lanes == nil {
		return nil
	}
	answers := map[domain.PullRequestNumber]commandLanesAnswer{}
	for _, number := range slices.Sorted(maps.Keys(snapshot.PullRequests)) {
		pullRequest := snapshot.PullRequests[number]
		if pullRequest.State != domain.PullRequestOpen {
			continue
		}
		answer, asked := e.commandLanes[number]
		if !asked || !answer.answers(pullRequest) {
			lanes, err := e.Lanes.LanesOf(ctx, pullRequest)
			if err != nil {
				return err
			}
			answer = commandLanesAnswer{head: pullRequest.Head, changedFiles: pullRequest.ChangedFiles, lanes: lanes}
		}
		answers[number] = answer
		pullRequest.CommandLanes = slices.Clone(answer.lanes)
	}
	e.commandLanes = answers
	return nil
}

// readBatchPullRequests reads the batch branches and the open pull request
// from each: one request a branch, at once like the snapshot's other reads,
// since one after another they are the slowest read of a chain of batches.
// Every batch branch, not only the state's: a reconcile that stopped before
// writing the state may have opened the pull request of a batch this one
// rebuilds under the same BatchID.
func (e *Executor) readBatchPullRequests(ctx context.Context, snapshot *domain.Snapshot) error {
	branches, err := e.GitHub.BatchBranches(ctx)
	if err != nil {
		return err
	}
	numbers := make([]domain.PullRequestNumber, len(branches))
	reads, ctx := readsWithin(ctx)
	defer reads.stop()
	for i, branch := range branches {
		reads.do(func() (err error) {
			numbers[i], err = e.GitHub.OpenPullRequestFrom(ctx, branch)
			return err
		})
	}
	if err := reads.wait(); err != nil {
		return err
	}
	snapshot.BatchBranches = branches
	for i, branch := range branches {
		if numbers[i] != 0 {
			snapshot.OpenBatchPullRequests[branch] = true
			snapshot.BatchPullRequests[branch] = numbers[i]
		}
	}
	return nil
}

// workflowRunsGoing reads which of the batches' workflow runs to rerun have
// not completed, at once: a batch that failed or was cancelled is rerun
// only once they have.
func (e *Executor) workflowRunsGoing(ctx context.Context, state *domain.State,
	snapshot *domain.Snapshot,
) (map[domain.WorkflowRunID]bool, error) {
	var runs []domain.WorkflowRunID
	for _, batch := range state.Batches {
		for _, run := range snapshot.BatchVerdicts[batch.ID].WorkflowRunsToRerun() {
			if !slices.Contains(runs, run) {
				runs = append(runs, run)
			}
		}
	}
	going := make([]bool, len(runs))
	reads, ctx := readsWithin(ctx)
	defer reads.stop()
	for i, run := range runs {
		reads.do(func() (err error) {
			going[i], err = e.GitHub.WorkflowRunGoing(ctx, run)
			return err
		})
	}
	if err := reads.wait(); err != nil {
		return nil, err
	}
	result := map[domain.WorkflowRunID]bool{}
	for i, run := range runs {
		if going[i] {
			result[run] = true
		}
	}
	return result, nil
}

// reads runs a snapshot's independent reads at once and keeps the first
// error. That error fails the snapshot, so it stops the other reads: one
// still waiting to be sent again would only hold the reconcile for an answer
// nothing uses.
type reads struct {
	group sync.WaitGroup
	mu    sync.Mutex
	err   error
	stop  context.CancelFunc
}

// readsWithin is reads and the context its reads take, which ends at the
// first error; stop ends it once the reads are done with.
func readsWithin(ctx context.Context) (*reads, context.Context) {
	ctx, stop := context.WithCancel(ctx)
	return &reads{stop: stop}, ctx
}

func (r *reads) do(read func() error) {
	r.group.Go(func() {
		if err := read(); err != nil {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.err == nil {
				// Kept before the others are stopped: theirs is then only
				// "context canceled", which says nothing.
				r.err = err
				r.stop()
			}
		}
	})
}

func (r *reads) wait() error {
	r.group.Wait()
	return r.err
}

// A commit to the state branch says what the reconcile did: its events, after
// stateCommitPrefix. Git sets no limit on a subject; stateCommitSubjectLimit
// characters is the queue's own, chosen to keep the state branch's log
// readable after a reconcile with many events.
const (
	stateCommitPrefix       = "merge queue: "
	stateCommitSubjectLimit = 200
)

// Reconcile is one reconcile: read, plan, apply, write the State.
func (e *Executor) Reconcile(ctx context.Context) (*Report, error) {
	report := &Report{}
	e.judged = nil
	state, version, err := e.Store.Load(ctx)
	if err != nil {
		return report, fmt.Errorf("reading the state: %w", err)
	}
	snapshot, err := e.ReadSnapshot(ctx, state)
	if err != nil {
		return report, fmt.Errorf("reading the snapshot: %w", err)
	}
	report.Requirements = domain.RequirementNames(snapshot.Requirements)
	report.Capacity, report.CapacityReason = snapshot.Capacity, snapshot.CapacityReason
	e.judged = map[domain.CommitSHA]domain.Outcome{}
	for _, batch := range state.Batches {
		e.judged[batch.Candidate] = snapshot.BatchVerdicts[batch.ID].Outcome
	}

	reconciliation := e.Planner.Begin(state, snapshot)
	applier := &applier{executor: e, report: report}
	reconciliation.AdmitAndWithdraw()
	for landing := reconciliation.NextLanding(); landing != nil; landing = reconciliation.NextLanding() {
		if err := applier.applyUpTo(ctx, reconciliation.Actions(), nil); err != nil {
			return report, err
		}
		reconciliation.RecordLanding(applier.fastForwardBase(ctx, *landing))
	}
	reconciliation.PreemptForHotfix()
	for build := reconciliation.NextBatch(); build != nil; build = reconciliation.NextBatch() {
		if err := applier.applyUpTo(ctx, reconciliation.Actions(), nil); err != nil {
			return report, err
		}
		outcome, err := applier.buildBatch(ctx, *build)
		if err != nil {
			// Its entries stay queued and the next reconcile tries again;
			// what this one already decided is still applied and saved.
			slog.Error("could not build or push a batch", "batch", int(build.Batch), "error", err)
			report.Errors = append(report.Errors, fmt.Sprintf("batch %d: %v", build.Batch, err))
			reconciliation.RecordBuildFailed()
			break
		}
		reconciliation.RecordBatchBuilt(outcome)
	}
	plan := reconciliation.Finish()
	if err := applier.applyUpTo(ctx, plan.Actions, plan.State); err != nil {
		return report, err
	}
	for _, event := range plan.Events {
		report.Events = append(report.Events, event.Describe())
		slog.Info(event.Describe(), eventAttributes(event)...)
	}
	report.Analytics = domain.Analyze(plan.State, e.Clock.Now(), domain.AnalyticsWindow).Markdown()
	message := "no change"
	if len(report.Events) > 0 {
		message = strings.Join(report.Events, "; ")
	}
	if e.DryRun {
		slog.Info("dry run: state not saved")
		return report, nil
	}
	subject := truncate(stateCommitPrefix+message, stateCommitSubjectLimit)
	unchanged, err := sameState(state, plan.State)
	if err != nil {
		return report, fmt.Errorf("writing the state: %w", err)
	}
	if unchanged && version != "" {
		// Every write is a commit on the state branch, and a reconcile that
		// changed nothing has nothing to record: most reconciles of a quiet
		// queue are the schedule's, and find it as they left it. A state never
		// saved is still written, so the first reconcile makes the branch.
		slog.Info("the state is unchanged: not written")
	} else if _, err := e.Store.Save(ctx, plan.State, version, subject); err != nil {
		return report, fmt.Errorf("writing the state: %w", err)
	}
	if e.Notifier != nil {
		if err := e.Notifier.Notify(ctx, plan.Events); err != nil {
			slog.Warn("notifying failed", "error", err)
			report.Warnings = append(report.Warnings, strings.Split(err.Error(), "\n")...)
		}
	}
	return report, nil
}

// applier applies a reconcile's actions in order as the planner produces
// them. The step actions (FastForwardBase, BuildBatch) are applied by the
// step that asked for them; applyUpTo skips them.
type applier struct {
	executor *Executor
	report   *Report
	applied  int
}

// write makes one write, listing it in the report once it is made.
func (a *applier) write(action domain.Action, write func() error) error {
	description := action.Describe()
	if a.executor.DryRun {
		slog.Info("dry run: would "+description, logAttributes(action)...)
	} else {
		slog.Info(description, logAttributes(action)...)
		if err := write(); err != nil {
			return err
		}
	}
	a.report.Writes = append(a.report.Writes, description)
	return nil
}

// domainTypeName is the name of a domain action's or event's type, as the
// logs name it: FastForwardBase, BatchLanded.
func domainTypeName(value any) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", value), "domain.")
}

// eventAttributes are an event's structured log keys: event, and entry,
// batch, attempt and reason where it has them.
func eventAttributes(event domain.Event) []any {
	attributes := []any{"event", domainTypeName(event)}
	switch e := event.(type) {
	case domain.EntryQueued:
		attributes = append(attributes, "entry", int(e.Entry))
	case domain.EntryDeparted:
		attributes = append(attributes, "entry", int(e.Entry), "reason", e.Reason.Text())
	case domain.BatchFormed:
		attributes = append(attributes, "batch", int(e.Batch.ID))
	case domain.BatchAbandoned:
		attributes = append(attributes, "batch", int(e.Batch.ID))
	case domain.BatchLanded:
		attributes = append(attributes, "batch", int(e.Batch.ID))
	case domain.AttemptStarted:
		attributes = append(attributes, "batch", int(e.Batch.ID), "attempt", e.Attempt)
	case domain.SecondStageStarted:
		attributes = append(attributes, "batch", int(e.Batch.ID))
	case domain.LandingFrozen:
		attributes = append(attributes, "batch", int(e.Batch.ID))
	case domain.BatchLandedThrough:
		// The batch whose candidate the base moves to; the event's text
		// names the batches before it that land with it.
		attributes = append(attributes, "batch", int(e.Through.ID))
	case domain.FlakeRecorded:
		attributes = append(attributes, "batch", int(e.Batch.ID))
	}
	return attributes
}

// logAttributes are an action's structured log keys: action, and entry,
// batch and attempt where it has them.
func logAttributes(action domain.Action) []any {
	attributes := []any{"action", domainTypeName(action)}
	switch act := action.(type) {
	case domain.PushBatchBranch:
		attributes = append(attributes, "batch", int(act.Batch))
	case domain.OpenBatchPullRequest:
		attributes = append(attributes, "batch", int(act.Batch))
	case domain.FastForwardBase:
		attributes = append(attributes, "batch", int(act.Batch))
	case domain.RerunFailedJobs:
		attributes = append(attributes, "batch", int(act.Batch), "attempt", act.Attempt)
	case domain.WriteStatusComment:
		attributes = append(attributes, "entry", int(act.Entry))
	case domain.SetCommitStatus:
		attributes = append(attributes, "entry", int(act.Entry))
	case domain.RemoveLabels:
		attributes = append(attributes, "entry", int(act.Entry))
	case domain.ClosePullRequest:
		attributes = append(attributes, "entry", int(act.Entry))
	case domain.RetargetPullRequest:
		attributes = append(attributes, "entry", int(act.Entry), "landed", int(act.Landed))
	case domain.DisableAutoMerge:
		attributes = append(attributes, "entry", int(act.Entry))
	case domain.CancelOwnChecks:
		attributes = append(attributes, "entry", int(act.Entry), "commit", act.Head.Short())
	case domain.DeleteHeadBranch:
		attributes = append(attributes, "entry", int(act.Entry))
	}
	return attributes
}

// applyUpTo applies every action not yet applied. state, when given, records
// the status comments written for entries still queued.
func (a *applier) applyUpTo(ctx context.Context, actions []domain.Action, state *domain.State) error {
	for ; a.applied < len(actions); a.applied++ {
		if err := a.apply(ctx, actions[a.applied], state); err != nil {
			return fmt.Errorf("%s: %w", actions[a.applied].Describe(), err)
		}
	}
	return nil
}

func (a *applier) apply(ctx context.Context, action domain.Action, state *domain.State) error {
	gh := a.executor.GitHub
	write := func(perform func() error) error { return a.write(action, perform) }
	switch act := action.(type) {
	case domain.FastForwardBase, domain.BuildBatch:
		return nil // applied by their step
	case domain.CreateLabel:
		return write(func() error { return gh.CreateLabel(ctx, act.Label, act.Colour) })
	case domain.WriteDashboard:
		return write(func() error { return gh.WriteDashboard(ctx, act.Label, act.Body) })
	case domain.DeleteBranch:
		return write(func() error { return gh.DeleteBranch(ctx, act.Branch) })
	case domain.DeleteHeadBranch:
		// Deleting a branch an open pull request targets closes that pull
		// request.
		targeted, err := gh.HasOpenPullRequestInto(ctx, act.Branch)
		if err != nil || targeted {
			return err
		}
		return write(func() error { return gh.DeleteBranch(ctx, act.Branch) })
	case domain.OpenBatchPullRequest:
		if !a.executor.CanOpenPullRequests {
			// Branch protection counts checks only from pull_request workflow
			// runs, and a pull request the workflow token opens starts none.
			slog.Warn("a batch needs a pull request to start its checks: set MERGE_QUEUE_TOKEN, or open it by hand",
				"batch", int(act.Batch), "branch", act.Branch)
			a.report.AwaitingPullRequest = append(a.report.AwaitingPullRequest, act.Branch)
			return nil
		}
		return write(func() error {
			return gh.OpenPullRequest(ctx, act.Branch, a.executor.settings().Base, act.Title, act.Body)
		})
	case domain.WriteStatusComment:
		return write(func() error {
			comment, err := gh.WriteStatusComment(ctx, act.Entry, act.Comment, act.Body)
			if err == nil && state != nil && comment != 0 {
				state.RecordStatusComment(act.Entry, comment, act.Digest)
			}
			return err
		})
	case domain.SetCommitStatus:
		return write(func() error { return gh.SetCommitStatus(ctx, act.Commit, act.State, act.Description) })
	case domain.RemoveLabels:
		labels := slices.Sorted(slices.Values(act.Labels))
		return write(func() error {
			for _, label := range labels {
				if _, err := gh.RemoveLabel(ctx, act.Entry, label); err != nil {
					return err
				}
			}
			return nil
		})
	case domain.ClosePullRequest:
		return write(func() error { return gh.ClosePullRequest(ctx, act.Entry) })
	case domain.RetargetPullRequest:
		return write(func() error { return gh.RetargetPullRequest(ctx, act.Entry, act.Base) })
	case domain.DisableAutoMerge:
		return write(func() error { return gh.DisableAutoMerge(ctx, act.NodeID) })
	case domain.RerunFailedJobs:
		return write(func() error { return gh.RerunFailedJobs(ctx, act.WorkflowRun) })
	case domain.CancelOwnChecks:
		return write(func() error { return gh.CancelOwnChecks(ctx, act.Entry, act.Head) })
	case domain.DispatchWorkflow:
		return write(func() error { return gh.DispatchWorkflow(ctx, act.Workflow, act.Ref) })
	}
	return fmt.Errorf("unknown action %T", action)
}

// fastForwardBase lands a batch, reporting whether the base moved. A
// landing that fails (protection refusing it, until a rule the queue's
// checks do not cover is met) is a warning: the batch stays, and the next
// reconcile tries again.
func (a *applier) fastForwardBase(ctx context.Context, landing domain.FastForwardBase) bool {
	if !a.executor.MayLand {
		slog.Info(landing.Describe()+": left to the reconcile on Actions", "batch", int(landing.Batch))
		return false
	}
	if a.executor.DryRun {
		_ = a.write(landing, func() error { return nil })
		return false
	}
	err := a.write(landing, func() error {
		return a.executor.GitHub.FastForward(ctx, a.executor.settings().Base, landing.Candidate)
	})
	if err != nil {
		slog.Warn("landing was refused", "batch", int(landing.Batch), "error", err)
		// Say what follows: a bare 422 reads as a failure someone must fix,
		// and most are protection waiting on something that then arrives.
		a.report.Warnings = append(a.report.Warnings, fmt.Sprintf("landing batch %d: GitHub refused the fast-forward, "+
			"so the batch stays and the next reconcile tries again (protection may require more than the queue's "+
			"required checks, such as each pull request's own): %v", landing.Batch, err))
		return false
	}
	return true
}

// buildBatch builds a batch and pushes it to its batch branch.
func (a *applier) buildBatch(ctx context.Context, build domain.BuildBatch) (domain.BuildOutcome, error) {
	slog.Info("building batch", "batch", int(build.Batch), "commit", build.BatchBase.Short())
	outcome, err := a.executor.Git.BuildBatch(ctx, build)
	if err != nil || len(outcome.Applied) == 0 {
		return outcome, err
	}
	push := domain.PushBatchBranch{Batch: build.Batch, Branch: build.Branch, Candidate: outcome.Candidate}
	err = a.write(push, func() error { return a.executor.Git.Push(ctx, outcome.Candidate, build.Branch) })
	return outcome, err
}

// sameState reports whether two states are written as the same state file.
func sameState(before, after *domain.State) (bool, error) {
	was, err := before.Encode()
	if err != nil {
		return false, err
	}
	is, err := after.Encode()
	if err != nil {
		return false, err
	}
	return bytes.Equal(was, is), nil
}

// truncate keeps the first n characters of text.
func truncate(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n])
}

// ErrNoWorkflow is a dispatch with no calling workflow to dispatch.
var ErrNoWorkflow = errors.New("cannot tell which workflow to dispatch: GITHUB_WORKFLOW_REF is not set")

// DispatchReconcile starts a workflow run of the calling workflow on the
// base. A dispatch made with the workflow token starts a workflow run,
// unlike its pushes, pull requests and labels.
func (e *Executor) DispatchReconcile(ctx context.Context, workflow string) error {
	if workflow == "" {
		return ErrNoWorkflow
	}
	description := "dispatch the next reconcile: " + workflow
	if e.DryRun {
		slog.Info("dry run: would " + description)
		return nil
	}
	slog.Info(description)
	return e.GitHub.DispatchWorkflow(ctx, workflow, e.settings().Base)
}

// RefreshStatusComment rewrites one entry's status comment from the saved
// state and what GitHub reports now, without reconciling. False if it is not
// queued.
//
// It reads the State and never writes it, so it runs outside the queue's
// concurrency group and is never superseded there. The next reconcile still
// compares against the digest it saved and rewrites the comment whenever
// what it finds differs. In a dry run it reads all the same and logs the two
// writes instead of making them.
func (e *Executor) RefreshStatusComment(ctx context.Context, number domain.PullRequestNumber) (bool, error) {
	state, _, err := e.Store.Load(ctx)
	if err != nil {
		return false, fmt.Errorf("reading the state: %w", err)
	}
	entry := state.Entries[number]
	if entry == nil {
		return false, nil
	}
	requirements, err := e.GitHub.CheckRequirements(ctx)
	if err != nil {
		return false, err
	}
	pullRequests, err := e.GitHub.PullRequests(ctx, []domain.PullRequestNumber{number}, e.settings().OwnRequirements(requirements))
	if err != nil {
		return false, err
	}
	snapshot := &domain.Snapshot{PullRequests: pullRequests, BatchVerdicts: map[domain.BatchID]domain.Verdict{}}
	if snapshot.Freezes, err = e.GitHub.Freezes(ctx, e.settings().FreezeLabel); err != nil {
		return false, err
	}
	if batch := state.BatchHolding(number); batch != nil {
		checks, err := e.GitHub.ChecksOn(ctx, batch.Candidate)
		if err != nil {
			return false, err
		}
		if snapshot.BatchVerdicts[batch.ID], err = domain.Judge(checks, requirements); err != nil {
			return false, err
		}
	}
	view, ok := e.Planner.ViewEntry(state, snapshot, number)
	if !ok {
		return false, nil
	}
	body := domain.QueuedComment(view, e.GitHub.Repository(), e.settings().QueueLabel)
	// Through writeCommand, as every write a command makes: a dry run of
	// /queue status reads all of the above and writes neither.
	err = e.writeCommand(fmt.Sprintf("write the status comment on %s", number), func() error {
		_, err := e.GitHub.WriteStatusComment(ctx, number, entry.StatusComment, body)
		return err
	})
	if err != nil {
		return false, err
	}
	description := domain.CommitStatusDescription(view.Summary)
	return true, e.writeCommand(
		fmt.Sprintf("set merge-queue status %s on %s", domain.StatusPending, entry.QueuedHead.Short()),
		func() error {
			return e.GitHub.SetCommitStatus(ctx, entry.QueuedHead, domain.StatusPending, description)
		})
}

// BatchInFlight reports whether the saved state has a batch testing.
func (e *Executor) BatchInFlight(ctx context.Context) (bool, error) {
	state, _, err := e.Store.Load(ctx)
	if err != nil {
		return false, fmt.Errorf("reading the state: %w", err)
	}
	return len(state.Batches) > 0, nil
}

// Polling while batches are testing. Each poll is two GETs a batch (its
// candidate's check runs and statuses), the batches' at once, asked with the
// ETags of the last answers: GitHub answers 304 while nothing changed, which
// costs nothing against the workflow token's 1,000 requests an hour per
// repository, so the queue can poll every five seconds and land within
// seconds of the last check. Only polls that see a change count, a few dozen
// a batch. Should the limit run low anyway (less than one part in
// LowRateLimitDivisor left, a quarter), polls fall back to every thirty
// seconds. A full reconcile when a batch's verdict changes, and otherwise at
// least every five minutes: a batch whose verdict is settled but that stays
// (passed while frozen, refused by protection or behind a batch still
// testing, failed while pending_failure_depth waits) is reconciled that
// often, not every poll. Events that arrive meanwhile wait behind this one
// in its concurrency group, and five minutes is the schedule's interval they
// would otherwise wait for.
const (
	PollInterval      = 5 * time.Second
	SlowPollInterval  = 30 * time.Second
	ReconcileInterval = 5 * time.Minute
	// LowRateLimitDivisor is what the hourly limit is divided by for the
	// number of requests left below which the rate limit runs low. A quarter
	// is the queue's own choice: it leaves the reconciles requests until the
	// limit resets.
	LowRateLimitDivisor = 4
)

// pollInterval is PollInterval, or SlowPollInterval once the rate limit
// runs low.
func (e *Executor) pollInterval() time.Duration {
	if remaining, limit := e.GitHub.RateLimit(); limit > 0 && remaining < limit/LowRateLimitDivisor {
		return SlowPollInterval
	}
	return PollInterval
}

// WaitForBatchVerdict returns when the verdict of a batch in flight changes
// from the one the last reconcile judged (pending, for a batch it did not
// judge), ReconcileInterval passes, or the deadline comes.
//
// Every batch is watched, not only the first: the queue lands through a
// later batch that passed, and bisects one that failed, without the first
// batch's verdict changing.
func (e *Executor) WaitForBatchVerdict(ctx context.Context, deadline time.Time) error {
	state, _, err := e.Store.Load(ctx)
	if err != nil || len(state.Batches) == 0 {
		return err
	}
	requirements, err := e.GitHub.CheckRequirements(ctx)
	if err != nil {
		return err
	}
	until := e.Clock.Now().Add(ReconcileInterval)
	if deadline.Before(until) {
		until = deadline
	}
	for e.Clock.Now().Before(until) {
		if err := e.Clock.Sleep(ctx, e.pollInterval()); err != nil {
			return err
		}
		changed, err := e.batchVerdictChanged(ctx, state.Batches, requirements)
		if err != nil || changed {
			return err
		}
	}
	return nil
}

// batchVerdictChanged polls the batches' checks, at once so that a poll
// takes no longer with more batches, and reports whether any batch's
// outcome is no longer the one the last reconcile judged.
func (e *Executor) batchVerdictChanged(ctx context.Context, batches []*domain.Batch,
	requirements []domain.CheckRequirement,
) (bool, error) {
	reads, ctx := readsWithin(ctx)
	defer reads.stop()
	checks := e.readBatchChecks(ctx, reads, batches)
	if err := reads.wait(); err != nil {
		return false, err
	}
	verdicts, err := judgeBatches(batches, checks, requirements)
	if err != nil {
		return false, err
	}
	for _, batch := range batches {
		judged, ok := e.judged[batch.Candidate]
		if !ok {
			judged = domain.Pending
		}
		if outcome := verdicts[batch.ID].Outcome; outcome != judged {
			slog.Info("a batch's verdict changed", "batch", int(batch.ID), "from", judged, "outcome", outcome)
			return true, nil
		}
	}
	return false, nil
}
