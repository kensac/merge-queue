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
		Number int    `json:"number"`
		Body   string `json:"body"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"issue"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// writePermissions are the collaborator permissions that may tick the
// dashboard's boxes: an edit carries no author association to judge by.
var writePermissions = []string{"admin", "maintain", "write"}

// ApplyDashboardEdit acts on the boxes ticked on the dashboard issue, then
// unticks them. Like a /queue comment, each box becomes a change of labels
// (or, for "Reconcile now", none), so it runs outside the queue's
// concurrency group and dispatches workflow to reconcile now. Only an editor
// who can write to the repository is obeyed; anyone else's ticks are only
// unticked.
func (e *Executor) ApplyDashboardEdit(ctx context.Context, event IssueEvent, workflow string) error {
	settings := e.settings()
	if event.Action != actionEdited || !slices.ContainsFunc(event.Issue.Labels, func(label struct {
		Name string `json:"name"`
	}) bool {
		return domain.LabelName(label.Name).Is(settings.DashboardLabel)
	}) {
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
	act := false
	if len(ticked) > 0 {
		permission, err := e.GitHub.Permission(ctx, event.Sender.Login)
		if err != nil {
			return fmt.Errorf("reading %s's permission: %w", event.Sender.Login, err)
		}
		if slices.Contains(writePermissions, permission) {
			act = true
		} else {
			slog.Warn("ignoring boxes ticked by someone who cannot write", "user", event.Sender.Login,
				"permission", permission)
		}
	}
	reconcile := false
	for _, box := range ticked {
		if !act {
			break
		}
		changed, err := e.applyBox(ctx, box, issue)
		if err != nil {
			return err
		}
		reconcile = reconcile || changed || box.Action == domain.BoxReconcile
	}
	if err := e.untick(ctx, issue); err != nil {
		return err
	}
	if reconcile {
		return e.DispatchReconcile(ctx, workflow)
	}
	return nil
}

// applyBox does what one box says, as label changes; whether it changed any.
func (e *Executor) applyBox(ctx context.Context, box domain.Box, dashboard domain.PullRequestNumber) (bool, error) {
	settings := e.settings()
	var target []domain.PullRequestNumber
	var change commands.LabelChange
	switch box.Action {
	case domain.BoxReconcile:
		return false, nil
	case domain.BoxFreeze:
		target, change = []domain.PullRequestNumber{dashboard}, commands.LabelChange{Add: []domain.LabelName{settings.FreezeLabel}}
	case domain.BoxUnfreeze:
		freezes, err := e.GitHub.Freezes(ctx, settings.FreezeLabel)
		if err != nil {
			return false, err
		}
		for _, freeze := range freezes {
			target = append(target, domain.PullRequestNumber(freeze.Issue))
		}
		change = commands.LabelChange{Remove: []domain.LabelName{settings.FreezeLabel}}
	default:
		command := map[string]commands.Command{
			domain.BoxRequeue: commands.Enqueue, domain.BoxDequeue: commands.Dequeue, domain.BoxHotfix: commands.Hotfix,
		}[box.Action]
		var err error
		if change, err = commands.LabelChangeOf(commands.Invocation{Command: command}, settings); err != nil {
			return false, err
		}
		target = []domain.PullRequestNumber{box.PullRequest}
	}
	changed := false
	for _, number := range target {
		if len(change.Add) > 0 {
			if err := e.writeCommand(fmt.Sprintf("add labels %v to %s for the dashboard's %s box", change.Add, number, box.Action),
				func() error { return e.GitHub.AddLabels(ctx, number, change.Add) }); err != nil {
				return false, err
			}
			changed = true
		}
		for _, label := range change.Remove {
			removed, err := e.removeLabel(ctx, number, label,
				fmt.Sprintf("remove label %s from %s for the dashboard's %s box", label, number, box.Action))
			if err != nil {
				return false, err
			}
			changed = changed || removed
		}
	}
	return changed, nil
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
