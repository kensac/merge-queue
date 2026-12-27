package executor

import (
	"context"
	"fmt"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Lanes names the lanes a pull request is in ([lanes] command). The
// adapter is internal/lanecommand.
type Lanes interface {
	LanesOf(ctx context.Context, pullRequest *domain.PullRequest) ([]string, error)
}

// GitHub is what the executor reads from and writes to GitHub. The adapter
// is internal/githubapi.
type GitHub interface {
	// Repository is owner/name.
	Repository() string
	// RateLimit is the primary rate limit GitHub last reported: requests
	// left and the hourly limit, 0 and 0 before it said.
	RateLimit() (remaining, limit int)

	CheckRequirements(ctx context.Context) ([]domain.CheckRequirement, error)
	// PullRequests is every open pull request carrying a queue label, plus
	// the numbers given whatever their state, each with its own verdict
	// judged against the requirements.
	PullRequests(ctx context.Context, numbers []domain.PullRequestNumber,
		requirements []domain.CheckRequirement) (map[domain.PullRequestNumber]*domain.PullRequest, error)
	BranchHead(ctx context.Context, branch domain.BranchName) (domain.CommitSHA, error)
	// Contains reports whether descendant contains ancestor.
	Contains(ctx context.Context, ancestor, descendant domain.CommitSHA) (bool, error)
	ChecksOn(ctx context.Context, commit domain.CommitSHA) ([]domain.Check, error)
	// OpenPullRequestFrom is the open pull request from branch; 0 if none.
	OpenPullRequestFrom(ctx context.Context, branch domain.BranchName) (domain.PullRequestNumber, error)
	HasOpenPullRequestInto(ctx context.Context, branch domain.BranchName) (bool, error)
	BatchBranches(ctx context.Context) ([]domain.BranchName, error)
	// Freezes are the open issues and pull requests carrying the label.
	Freezes(ctx context.Context, label domain.LabelName) ([]domain.Freeze, error)
	// Permission is a user's permission on the repository: admin, maintain,
	// write, triage, read or none.
	Permission(ctx context.Context, user string) (string, error)
	// IssueBody and SetIssueBody read and write an issue's body.
	IssueBody(ctx context.Context, issue domain.PullRequestNumber) (string, error)
	SetIssueBody(ctx context.Context, issue domain.PullRequestNumber, body string) error
	MissingLabels(ctx context.Context, labels []domain.LabelName) ([]domain.LabelName, error)
	// Capacity is how many batches may test at once, and why.
	Capacity(ctx context.Context) (int, string, error)

	CreateLabel(ctx context.Context, label domain.LabelName, colour string) error
	// WriteDashboard writes the body of the open issue carrying the label
	// and the dashboard's marker, opening one if there is none.
	WriteDashboard(ctx context.Context, label domain.LabelName, body string) error
	// FastForward moves a branch to a commit that contains its head; branch
	// protection may refuse.
	FastForward(ctx context.Context, branch domain.BranchName, commit domain.CommitSHA) error
	DeleteBranch(ctx context.Context, branch domain.BranchName) error
	OpenPullRequest(ctx context.Context, head, base domain.BranchName, title, body string) error
	// WriteStatusComment edits comment, or (when it is nil or gone) the
	// comment carrying the status marker, or creates one; it returns the id
	// of the comment written.
	WriteStatusComment(ctx context.Context, entry domain.PullRequestNumber, comment *domain.CommentID,
		body string) (domain.CommentID, error)
	ReplyToComment(ctx context.Context, entry domain.PullRequestNumber, body string) error
	AcknowledgeComment(ctx context.Context, comment domain.CommentID) error
	SetCommitStatus(ctx context.Context, commit domain.CommitSHA, state domain.CommitStatusState,
		description string) error
	AddLabels(ctx context.Context, entry domain.PullRequestNumber, labels []domain.LabelName) error
	// RemoveLabel removes a label, reporting whether the pull request
	// carried it; one it does not carry is no error.
	RemoveLabel(ctx context.Context, entry domain.PullRequestNumber, label domain.LabelName) (bool, error)
	ClosePullRequest(ctx context.Context, entry domain.PullRequestNumber) error
	RetargetPullRequest(ctx context.Context, number domain.PullRequestNumber, base domain.BranchName) error
	DisableAutoMerge(ctx context.Context, nodeID string) error
	RerunFailedJobs(ctx context.Context, workflowRun domain.WorkflowRunID) error
	// WorkflowRunGoing reports whether a workflow run has not completed:
	// it is still running, or rerunning.
	WorkflowRunGoing(ctx context.Context, workflowRun domain.WorkflowRunID) (bool, error)
	CancelOwnChecks(ctx context.Context, entry domain.PullRequestNumber, head domain.CommitSHA) error
	DispatchWorkflow(ctx context.Context, workflow string, ref domain.BranchName) error
}

// Git builds batches and pushes them. The adapter is internal/gitrepo.
type Git interface {
	BuildBatch(ctx context.Context, build domain.BuildBatch) (domain.BuildOutcome, error)
	Push(ctx context.Context, commit domain.CommitSHA, branch domain.BranchName) error
}

// Store keeps the State between reconciles. Version is the opaque token a
// save must name, "" for a state never saved; a save naming a version that
// is no longer current fails with domain.ErrStateConflict. The adapter is
// internal/statestore.
type Store interface {
	Load(ctx context.Context) (*domain.State, string, error)
	Save(ctx context.Context, state *domain.State, version, message string) (string, error)
}

// Notifier tells people what a reconcile did ([notify]), once its state is
// saved. A failure is reported, never fatal.
type Notifier interface {
	Notify(ctx context.Context, events []domain.Event) error
}

// Clock is time for the watch; tests replace it.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

// WallClock is the real clock.
type WallClock struct{}

// Now implements Clock.
func (WallClock) Now() time.Time { return time.Now() }

// Sleep implements Clock; it returns early when ctx is done.
func (WallClock) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("sleeping: %w", context.Cause(ctx))
	case <-timer.C:
		return nil
	}
}
