package executor

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/kensac/merge-queue/v2/internal/commands"
	"github.com/kensac/merge-queue/v2/internal/domain"
)

// IssueEvent is the part of an issues event the dashboard's boxes need.
type IssueEvent struct {
	Action string `json:"action"`
	Issue  struct {
		Number int          `json:"number"`
		Body   string       `json:"body"`
		Labels []eventLabel `json:"labels"`
	} `json:"issue"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// eventLabel is a label as an event's payload carries it.
type eventLabel struct {
	Name string `json:"name"`
}

// writePermissions are the collaborator permissions that may tick the
// dashboard's boxes: an edit carries no author association to judge by.
var writePermissions = []string{"admin", "maintain", "write"}

// boxCommands is the command each box stands for: a box changes labels as
// the /queue command of the same meaning does. "Reconcile now" changes none
// and is not here.
var boxCommands = map[string]commands.Command{
	domain.BoxFreeze:   commands.Freeze,
	domain.BoxUnfreeze: commands.Unfreeze,
	domain.BoxRequeue:  commands.Enqueue,
	domain.BoxDequeue:  commands.Dequeue,
	domain.BoxHotfix:   commands.Hotfix,
}

// ApplyDashboardEdit acts on the boxes ticked on the dashboard issue, then
// unticks them. Like a /queue comment, each box becomes a change of labels
// (or, for "Reconcile now", none), so it runs outside the queue's
// concurrency group and dispatches workflow to reconcile now. Only an editor
// who can write to the repository is obeyed; anyone else's ticks are only
// unticked.
func (e *Executor) ApplyDashboardEdit(ctx context.Context, event IssueEvent, workflow string) error {
	isDashboard := func(label eventLabel) bool {
		return domain.LabelName(label.Name).Is(e.settings().DashboardLabel)
	}
	if event.Action != actionEdited || !slices.ContainsFunc(event.Issue.Labels, isDashboard) {
		return nil
	}
	ticked, unknown := domain.TickedBoxes(event.Issue.Body)
	if len(ticked) == 0 && len(unknown) == 0 {
		return nil
	}
	for _, line := range unknown {
		slog.Warn("ignoring a ticked box the queue does not know", "box", line)
	}
	issue := domain.PullRequestNumber(event.Issue.Number)
	reconcile := false
	if len(ticked) > 0 {
		obeyed, err := e.mayTick(ctx, event.Sender.Login)
		if err != nil {
			return err
		}
		if obeyed {
			if reconcile, err = e.applyBoxes(ctx, ticked, issue); err != nil {
				return err
			}
		}
	}
	if err := e.untick(ctx, issue); err != nil {
		return err
	}
	if reconcile {
		return e.DispatchReconcile(ctx, workflow)
	}
	return nil
}

// mayTick reports whether the boxes login ticked are obeyed: only those of
// someone who can write to the repository.
func (e *Executor) mayTick(ctx context.Context, login string) (bool, error) {
	permission, err := e.GitHub.Permission(ctx, login)
	if err != nil {
		return false, fmt.Errorf("reading %s's permission: %w", login, err)
	}
	if !slices.Contains(writePermissions, permission) {
		slog.Warn("ignoring boxes ticked by someone who cannot write", "user", login, "permission", permission)
		return false, nil
	}
	return true, nil
}

// applyBoxes does what each ticked box says, reporting whether a reconcile
// is called for: a label changed, or "Reconcile now" was ticked.
func (e *Executor) applyBoxes(ctx context.Context, ticked []domain.Box, dashboard domain.PullRequestNumber) (bool, error) {
	reconcile := false
	for _, box := range ticked {
		if box.Action == domain.BoxReconcile {
			reconcile = true
			continue
		}
		changed, err := e.applyBox(ctx, box, dashboard)
		if err != nil {
			return false, err
		}
		reconcile = reconcile || changed
	}
	return reconcile, nil
}

// applyBox makes the label change of one box's command; whether it changed
// any label.
func (e *Executor) applyBox(ctx context.Context, box domain.Box, dashboard domain.PullRequestNumber) (bool, error) {
	command, known := boxCommands[box.Action]
	if !known {
		return false, fmt.Errorf("the dashboard's %s box stands for no command", box.Action)
	}
	change, err := commands.LabelChangeOf(commands.Invocation{Command: command}, e.settings())
	if err != nil {
		return false, err
	}
	targets, err := e.boxTargets(ctx, box, dashboard)
	if err != nil {
		return false, err
	}
	why := fmt.Sprintf(" for the dashboard's %s box", box.Action)
	changed := false
	for _, number := range targets {
		changedHere, err := e.applyLabelChange(ctx, number, change, why)
		if err != nil {
			return false, err
		}
		changed = changed || changedHere
	}
	return changed, nil
}

// boxTargets are the issues and pull requests a box's label change is made
// to: the dashboard itself to freeze, every issue freezing the queue to
// unfreeze, and otherwise the box's pull request.
func (e *Executor) boxTargets(ctx context.Context, box domain.Box, dashboard domain.PullRequestNumber,
) ([]domain.PullRequestNumber, error) {
	switch box.Action {
	case domain.BoxFreeze:
		return []domain.PullRequestNumber{dashboard}, nil
	case domain.BoxUnfreeze:
		freezes, err := e.GitHub.Freezes(ctx, e.settings().FreezeLabel)
		if err != nil {
			return nil, err
		}
		targets := make([]domain.PullRequestNumber, 0, len(freezes))
		for _, freeze := range freezes {
			targets = append(targets, domain.PullRequestNumber(freeze.Issue))
		}
		return targets, nil
	}
	return []domain.PullRequestNumber{box.PullRequest}, nil
}

// untick unticks every box on the dashboard as it is now, read again so as
// not to put back what a reconcile wrote since the edit.
func (e *Executor) untick(ctx context.Context, issue domain.PullRequestNumber) error {
	body, err := e.GitHub.IssueBody(ctx, issue)
	if err != nil {
		return fmt.Errorf("reading the dashboard: %w", err)
	}
	if unticked := domain.UntickBoxes(body); unticked != body {
		return e.writeCommand("untick the dashboard's boxes", func() error {
			return e.GitHub.SetIssueBody(ctx, issue, unticked)
		})
	}
	return nil
}
