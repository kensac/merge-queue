package domain

import (
	"fmt"
	"strings"
)

// Snapshot is what one reconcile read from GitHub. It is never persisted.
type Snapshot struct {
	Repository   string
	Requirements []CheckRequirement
	// PullRequests holds every open pull request carrying a queue label,
	// every pull request the state names, whatever its state now, and the
	// pull requests those are stacked on, which the stack order is read
	// from; each with its own verdict judged.
	PullRequests map[PullRequestNumber]*PullRequest
	BaseHead     CommitSHA
	// BatchVerdicts is each batch's candidate commit judged.
	BatchVerdicts map[BatchID]Verdict
	// WorkflowRunsGoing are those of the batches' workflow runs to rerun
	// (Verdict.WorkflowRunsToRerun) that have not completed: still running,
	// or rerunning since GitHub accepted a rerun. GitHub refuses to rerun a
	// workflow run until it completes.
	WorkflowRunsGoing map[WorkflowRunID]bool
	// Freezes are the open issues freezing the queue.
	Freezes []Freeze
	// LandedBatches are the batches, from the first, whose candidate commit
	// the base head already contains: a reconcile that landed them stopped
	// before writing the state.
	LandedBatches map[BatchID]bool
	// OpenBatchPullRequests names the batch branches that have an open
	// batch pull request.
	OpenBatchPullRequests map[BranchName]bool
	// BatchPullRequests numbers those pull requests, for links.
	BatchPullRequests map[BranchName]PullRequestNumber
	// BatchBranches is every branch named like a batch branch.
	BatchBranches []BranchName
	// MissingLabels are the queue's labels the repository does not have.
	MissingLabels []LabelName
	Capacity      int
	// CapacityReason says how Capacity was decided.
	CapacityReason string
	// Now is when the reconcile started, as the state records times.
	Now string
}

// Action is one write to GitHub or git.
type Action interface {
	// Describe says what the action does, for the log and a dry run.
	Describe() string
}

// CommitStatusContext is the context of the commit status the queue sets on
// a pull request's head.
const CommitStatusContext = "merge-queue"

// CommitStatusState is the state of the merge-queue commit status.
type CommitStatusState string

// The commit status states the queue sets.
const (
	StatusPending CommitStatusState = "pending"
	StatusSuccess CommitStatusState = "success"
	StatusFailure CommitStatusState = "failure"
)

// The actions.
type (
	// CreateLabel creates one of the queue's labels.
	CreateLabel struct {
		Label  LabelName
		Colour string
	}
	// PushBatchBranch pushes a built batch to its branch. It is never
	// planned: it is the second half of the BuildBatch step, which the
	// executor makes itself to report and log the push.
	PushBatchBranch struct {
		Batch     BatchID
		Branch    BranchName
		Candidate CommitSHA
	}
	// OpenBatchPullRequest opens the pull request whose CI tests a batch.
	OpenBatchPullRequest struct {
		Batch  BatchID
		Branch BranchName
		Title  string
		Body   string
	}
	// FastForwardBase lands a batch: the base branch moves to its candidate
	// commit, if protection allows.
	FastForwardBase struct {
		Batch     BatchID
		Candidate CommitSHA
	}
	// DeleteBranch deletes a branch the queue owns.
	DeleteBranch struct {
		Branch BranchName
		Why    string
	}
	// DeleteHeadBranch deletes a landed pull request's head branch, unless an
	// open pull request targets it (deleting it would close that one).
	DeleteHeadBranch struct {
		Entry  PullRequestNumber
		Branch BranchName
	}
	// WriteStatusComment writes an entry's status comment: it edits Comment
	// when known, else the comment carrying the marker, else creates one.
	// For an entry still queued, the executor records the comment and Digest
	// in the state.
	WriteStatusComment struct {
		Entry   PullRequestNumber
		Comment *CommentID
		Body    string
		Digest  string
	}
	// SetCommitStatus sets the merge-queue commit status on an entry's head.
	SetCommitStatus struct {
		Entry       PullRequestNumber
		Commit      CommitSHA
		State       CommitStatusState
		Description string
	}
	// RemoveLabels removes the queue's labels from a pull request.
	RemoveLabels struct {
		Entry  PullRequestNumber
		Labels []LabelName
	}
	// RetargetPullRequest points a pull request stacked on a landed one at
	// the base: what it was stacked on is on the base now.
	RetargetPullRequest struct {
		Entry PullRequestNumber
		Base  BranchName
		// Landed is the pull request it was stacked on.
		Landed PullRequestNumber
	}

	// WriteDashboard writes the dashboard issue, opening it if there is none.
	WriteDashboard struct {
		Label LabelName
		Body  string
	}

	// ClosePullRequest closes a landed pull request.
	ClosePullRequest struct {
		Entry PullRequestNumber
	}
	// DisableAutoMerge turns off GitHub's auto-merge on a queued pull request,
	// which would otherwise race its batch.
	DisableAutoMerge struct {
		Entry  PullRequestNumber
		NodeID string
	}
	// RerunFailedJobs starts a new attempt of a batch's cancelled or failed
	// jobs in one workflow run.
	RerunFailedJobs struct {
		Batch       BatchID
		Attempt     int
		WorkflowRun WorkflowRunID
	}
	// CancelOwnChecks cancels the workflow runs of the check workflows
	// still going on a batched entry's queued head, for its pull request
	// ([batching] own_checks = "supersede").
	CancelOwnChecks struct {
		Entry PullRequestNumber
		Head  CommitSHA
	}
	// DispatchWorkflow starts a workflow on a branch.
	DispatchWorkflow struct {
		Workflow string
		Ref      BranchName
	}
)

// Describe implements Action.
func (a CreateLabel) Describe() string { return "create label " + string(a.Label) }

// Describe implements Action.
func (a PushBatchBranch) Describe() string {
	return fmt.Sprintf("push %s to %s", a.Candidate.Short(), a.Branch)
}

// Describe implements Action.
func (a OpenBatchPullRequest) Describe() string {
	return "open the pull request for " + string(a.Branch)
}

// Describe implements Action.
func (a FastForwardBase) Describe() string {
	return fmt.Sprintf("fast-forward the base to %s (batch %d)", a.Candidate.Short(), a.Batch)
}

// Describe implements Action.
func (a DeleteBranch) Describe() string { return "delete branch " + string(a.Branch) }

// Describe implements Action.
func (a DeleteHeadBranch) Describe() string {
	return fmt.Sprintf("delete %s's head branch %s", a.Entry, a.Branch)
}

// Describe implements Action.
func (a WriteStatusComment) Describe() string {
	return "write the status comment on " + a.Entry.String()
}

// Describe implements Action.
func (a SetCommitStatus) Describe() string {
	return fmt.Sprintf("set merge-queue status %s on %s", a.State, a.Commit.Short())
}

// Describe implements Action.
func (a RemoveLabels) Describe() string {
	labels := make([]string, len(a.Labels))
	for i, label := range a.Labels {
		labels[i] = string(label)
	}
	return fmt.Sprintf("remove labels %s from %s", strings.Join(labels, ", "), a.Entry)
}

// Describe implements Action.
func (a WriteDashboard) Describe() string { return "write the dashboard issue" }

// Describe implements Action.
func (a ClosePullRequest) Describe() string { return "close " + a.Entry.String() }

// Describe implements Action.
func (a RetargetPullRequest) Describe() string {
	return fmt.Sprintf("retarget %s at %s (%s, which it is stacked on, landed)", a.Entry, a.Base, a.Landed)
}

// Describe implements Action.
func (a DisableAutoMerge) Describe() string { return "turn off auto-merge on " + a.Entry.String() }

// Describe implements Action.
func (a RerunFailedJobs) Describe() string {
	return fmt.Sprintf("rerun workflow run %d for batch %d (attempt %d)", a.WorkflowRun, a.Batch, a.Attempt)
}

// Describe implements Action.
func (a CancelOwnChecks) Describe() string {
	return fmt.Sprintf("cancel %s's own checks on %s: its batch tests what would land", a.Entry, a.Head.Short())
}

// Describe implements Action.
func (a DispatchWorkflow) Describe() string {
	return fmt.Sprintf("dispatch %s on %s", a.Workflow, a.Ref)
}

// Event is something that happened to the queue this reconcile, for the log,
// the job summary and the commit message of the state.
type Event interface {
	Describe() string
}

// The events.
type (
	// EntryQueued is a pull request becoming an entry.
	EntryQueued struct{ Entry PullRequestNumber }
	// EntryDeparted is an entry leaving without landing, or a labelled
	// pull request being refused entry.
	EntryDeparted struct {
		Entry  PullRequestNumber
		Reason DepartureReason
		Detail string
	}
	// BatchFormed is a batch being built and pushed.
	BatchFormed struct{ Batch *Batch }
	// BatchAbandoned is a batch given up before it could land.
	BatchAbandoned struct {
		Batch *Batch
		Why   string
	}
	// BatchHeld is the next batch waiting for more entries ([batching] wait).
	BatchHeld struct {
		Entries []PullRequestNumber
		Until   string
	}
	// BatchLanded is the base fast-forwarding to a batch's candidate commit.
	BatchLanded struct{ Batch *Batch }
	// AttemptStarted is a batch's cancelled checks being rerun, or with
	// Retry its failed checks, in case they are flaky.
	AttemptStarted struct {
		Batch   *Batch
		Attempt int
		Checks  []CheckName
		Retry   bool
	}

	// SecondStageStarted is a batch whose first-stage checks passed getting
	// its second-stage workflows dispatched.
	SecondStageStarted struct {
		Batch     *Batch
		Workflows []string
	}

	// LandingFrozen is a passed batch not landing while the queue is frozen.
	LandingFrozen struct {
		Batch   *Batch
		Freezes []Freeze
	}

	// BatchLandedThrough is batches landing because a batch built on them
	// passed: its candidate holds theirs.
	BatchLandedThrough struct {
		Batches []*Batch
		Through *Batch
		Why     string
	}

	// FlakeRecorded is checks that failed on a batch and passed when rerun.
	FlakeRecorded struct {
		Batch  *Batch
		Checks []CheckName
	}
)

// Describe implements Event.
func (e EntryQueued) Describe() string { return "queued " + e.Entry.String() }

// Describe implements Event.
func (e EntryDeparted) Describe() string {
	verb := "withdrew"
	if e.Reason.Evicted() {
		verb = "evicted"
	}
	detail := ""
	if e.Detail != "" {
		detail = " (" + e.Detail + ")"
	}
	return fmt.Sprintf("%s %s: %s%s", verb, e.Entry, e.Reason.Text(), detail)
}

// Describe implements Event.
func (e BatchFormed) Describe() string {
	described := fmt.Sprintf("formed batch %d on %s as %s: %s", e.Batch.ID, e.Batch.BatchBase.Short(),
		e.Batch.Candidate.Short(), Numbers(e.Batch.Entries))
	if e.Batch.Why != "" {
		described += " (" + e.Batch.Why + ")"
	}
	return described
}

// Describe implements Event.
func (e BatchHeld) Describe() string {
	return fmt.Sprintf("held %s until %s for more entries ([batching] wait)", Numbers(e.Entries), e.Until)
}

// Describe implements Event.
func (e BatchAbandoned) Describe() string {
	return fmt.Sprintf("abandoned batch %d: %s", e.Batch.ID, e.Why)
}

// Describe implements Event.
func (e BatchLanded) Describe() string {
	return fmt.Sprintf("landed batch %d (%s)", e.Batch.ID, Numbers(e.Batch.Entries))
}

// Describe implements Event.
func (e AttemptStarted) Describe() string {
	if e.Retry {
		return fmt.Sprintf("started attempt %d of batch %d: %s failed; rerunning in case it is flaky ([checks] retries)",
			e.Attempt, e.Batch.ID, joinNames(e.Checks))
	}
	return fmt.Sprintf("started attempt %d of batch %d: %s was cancelled", e.Attempt, e.Batch.ID, joinNames(e.Checks))
}

// Describe implements Event.
func (e FlakeRecorded) Describe() string {
	return fmt.Sprintf("recorded %s as flaky: it failed on batch %d, which landed", joinNames(e.Checks), e.Batch.ID)
}

// Describe implements Event.
func (e SecondStageStarted) Describe() string {
	return fmt.Sprintf("started the second stage of batch %d (%s): its other required checks passed",
		e.Batch.ID, strings.Join(e.Workflows, ", "))
}

// Describe implements Event.
func (e LandingFrozen) Describe() string {
	issues := make([]string, len(e.Freezes))
	for i, freeze := range e.Freezes {
		issues[i] = freeze.Issue.String()
	}
	return fmt.Sprintf("batch %d passed but does not land: the queue is frozen by %s", e.Batch.ID, strings.Join(issues, ", "))
}

// Describe implements Event.
func (e BatchLandedThrough) Describe() string {
	ids := make([]string, len(e.Batches))
	for i, batch := range e.Batches {
		ids[i] = fmt.Sprint(batch.ID)
	}
	return fmt.Sprintf("landing batch %s through batch %d: %s", strings.Join(ids, ", "), e.Through.ID, e.Why)
}

// Plan is what a reconcile decided: the actions to perform, in order, what
// happened, and the state to write once they are done.
type Plan struct {
	Actions []Action
	Events  []Event
	State   *State
}
