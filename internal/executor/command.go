package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/kensac/merge-queue/v2/internal/commands"
	"github.com/kensac/merge-queue/v2/internal/domain"
)

// CommentEvent is the part of an issue_comment event a command needs.
type CommentEvent struct {
	Issue struct {
		Number      int `json:"number"`
		PullRequest *struct {
			URL string `json:"url"`
		} `json:"pull_request"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"issue"`
	Comment struct {
		ID                int64  `json:"id"`
		Body              string `json:"body"`
		AuthorAssociation string `json:"author_association"`
		User              struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"comment"`
}

// ApplyCommentCommand applies the /queue command in an issue_comment event,
// if it is one, as a change of labels.
//
// A command's intent is only in its event until it is a label, so this runs
// in a job outside the queue's concurrency group, where GitHub keeps one
// pending workflow run and cancels the rest: a superseded one would lose it.
// Changing a label needs no serialising, and once it is a label any reconcile
// sees it. A label the workflow token changes starts no workflow, so a change
// dispatches workflow, the calling one, to reconcile now rather than at the
// next scheduled one. Only authors with one of associations may command.
func (e *Executor) ApplyCommentCommand(ctx context.Context, event CommentEvent, associations []string,
	workflow string,
) error {
	number := domain.PullRequestNumber(event.Issue.Number)
	invocation, isCommand, err := commands.Parse(event.Comment.Body)
	if event.Issue.PullRequest == nil && (err != nil || !invocation.Command.OnIssues()) {
		return nil // only freezing applies to an issue
	}
	var unknown *commands.UnknownError
	if errors.As(err, &unknown) {
		return e.writeCommand(fmt.Sprintf("reply to an unknown command on %s", number), func() error {
			return e.GitHub.ReplyToComment(ctx, number, unknown.Error())
		})
	}
	command := invocation.Command
	if !isCommand {
		return nil
	}
	if !commands.Authorised(event.Comment.AuthorAssociation, associations) {
		slog.Warn("ignoring /queue from an author without write access", "entry", int(number),
			"user", event.Comment.User.Login, "association", event.Comment.AuthorAssociation)
		return nil
	}
	change, err := commands.LabelChangeOf(invocation, e.settings())
	var unknownLevel *commands.UnknownLevelError
	if errors.As(err, &unknownLevel) {
		return e.writeCommand(fmt.Sprintf("reply to an unknown priority on %s", number), func() error {
			return e.GitHub.ReplyToComment(ctx, number, unknownLevel.Error())
		})
	}
	// Adding a label it already has changes nothing, so additions are not
	// filtered by the labels the event saw, which may be out of date.
	var remove []domain.LabelName
	for _, label := range event.Issue.Labels {
		if slices.Contains(change.Remove, domain.LabelName(label.Name)) {
			remove = append(remove, domain.LabelName(label.Name))
		}
	}
	if len(change.Add) > 0 {
		err := e.writeCommand(fmt.Sprintf("add labels %v to %s", change.Add, number), func() error {
			return e.GitHub.AddLabels(ctx, number, change.Add)
		})
		if err != nil {
			return err
		}
	}
	for _, label := range remove {
		err := e.writeCommand(fmt.Sprintf("remove label %s from %s", label, number), func() error {
			return e.GitHub.RemoveLabel(ctx, number, label)
		})
		if err != nil {
			return err
		}
	}
	if command == commands.Status {
		if _, err := e.RefreshStatusComment(ctx, number); err != nil {
			return err
		}
	}
	err = e.writeCommand(fmt.Sprintf("acknowledge /queue %s on %s", command, number), func() error {
		return e.GitHub.AcknowledgeComment(ctx, domain.CommentID(event.Comment.ID))
	})
	if err != nil {
		return err
	}
	if len(change.Add) > 0 || len(remove) > 0 {
		return e.DispatchReconcile(ctx, workflow)
	}
	return nil
}

func (e *Executor) writeCommand(description string, write func() error) error {
	if e.DryRun {
		slog.Info("dry run: would " + description)
		return nil
	}
	slog.Info(description)
	if err := write(); err != nil {
		return fmt.Errorf("%s: %w", description, err)
	}
	return nil
}
