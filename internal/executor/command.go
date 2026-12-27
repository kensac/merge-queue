package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/commands"
	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The actions of GitHub's webhook events the queue acts on, as the event
// payload's "action" spells them. A comment is a command when it is made, a
// dashboard's boxes are ticked by an edit.
const (
	actionCreated = "created"
	actionEdited  = "edited"
)

// CommentEvent is the part of an issue_comment event a command needs.
type CommentEvent struct {
	Action string `json:"action"`
	Issue  struct {
		Number      int `json:"number"`
		PullRequest *struct {
			URL string `json:"url"`
		} `json:"pull_request"`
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

// commandPermissions are the collaborator permissions that may command the
// queue: a command only changes labels, so it is obeyed from whoever GitHub
// lets label a pull request by hand, the triage role and above. Without
// this a /queue from someone who can only read would have the queue push
// their pull request's commits to a batch branch, where CI runs them with
// the repository's secrets.
var commandPermissions = []string{"admin", "maintain", "write", "triage"}

// roleAssociations are the associations of someone given a role on the
// repository, which may be only to read, so that role is checked. The owner
// may do anything, and any other association commands only where the
// configuration names it, to let in someone with no role to check: an app
// that comments, a past contributor.
var roleAssociations = []string{"MEMBER", "COLLABORATOR"}

// ApplyCommentCommand applies the /queue command in an issue_comment event,
// if it is one, as a change of labels.
//
// A command's intent is only in its event until it is a label, so this runs
// in a job outside the queue's concurrency group, where GitHub keeps one
// pending workflow run and cancels the rest: a superseded one would lose it.
// Changing a label needs no serialising, and once it is a label any reconcile
// sees it. A label the workflow token changes starts no workflow, so a change
// dispatches workflow, the calling one, to reconcile now rather than at the
// next scheduled one. Only authors with one of associations may command, and
// a member or collaborator only if they may label a pull request themselves.
//
// Only a comment being made is a command. A workflow that does not filter
// issue_comment by type also runs for edits and deletions, and those would
// apply an old command again: deleting a /queue comment would requeue.
func (e *Executor) ApplyCommentCommand(ctx context.Context, event CommentEvent, associations []string,
	workflow string,
) error {
	if event.Action != actionCreated {
		return nil
	}
	number := domain.PullRequestNumber(event.Issue.Number)
	invocation, isCommand, err := commands.Parse(event.Comment.Body)
	if event.Issue.PullRequest == nil && (err != nil || !invocation.Command.OnIssues()) {
		return nil // only freezing applies to an issue
	}
	command := invocation.Command
	if !isCommand {
		return nil
	}
	if !commands.Authorised(event.Comment.AuthorAssociation, associations) {
		// What decides is the association, not write access: say which
		// were allowed, so the log shows the key to change.
		slog.Warn("ignoring /queue from an author whose association is not in [queue] command_associations",
			"entry", int(number), "user", event.Comment.User.Login, "association", event.Comment.AuthorAssociation,
			"allowed", strings.Join(associations, ","))
		return nil
	}
	mayCommand, permissionErr := e.roleMayCommand(ctx, number, event)
	if permissionErr != nil || !mayCommand {
		return permissionErr
	}
	// Answered only once its author may command: the reply quotes the
	// comment, and the queue says nothing in a stranger's words.
	var unknown *commands.UnknownError
	if errors.As(err, &unknown) {
		return e.writeCommand(fmt.Sprintf("reply to an unknown command on %s", number), func() error {
			return e.GitHub.ReplyToComment(ctx, number, unknown.Error())
		})
	}
	change, err := commands.LabelChangeOf(invocation, e.settings())
	var unknownLevel *commands.UnknownLevelError
	if errors.As(err, &unknownLevel) {
		return e.writeCommand(fmt.Sprintf("reply to an unknown priority on %s", number), func() error {
			return e.GitHub.ReplyToComment(ctx, number, unknownLevel.Error())
		})
	}
	// The labels the event saw are those of when the comment was made, and
	// another command or a person may have changed them since, so the event
	// does not carry them here and the change is made whatever they were:
	// adding a label it has, or removing one it does not, changes nothing.
	changed, err := e.applyLabelChange(ctx, number, change, "")
	if err != nil {
		return err
	}
	if command == commands.Status {
		queued, err := e.RefreshStatusComment(ctx, number)
		if err != nil {
			return err
		}
		if !queued {
			// No status comment to rewrite: without a reply, whoever asked
			// would get a reaction and no status.
			err := e.writeCommand(fmt.Sprintf("reply that %s is not queued", number), func() error {
				return e.GitHub.ReplyToComment(ctx, number, commands.NotQueuedReply(e.settings().QueueLabel))
			})
			if err != nil {
				return err
			}
		}
	}
	err = e.writeCommand(fmt.Sprintf("acknowledge /queue %s on %s", command, number), func() error {
		return e.GitHub.AcknowledgeComment(ctx, domain.CommentID(event.Comment.ID))
	})
	if err != nil {
		return err
	}
	if changed {
		return e.DispatchReconcile(ctx, workflow)
	}
	return nil
}

// roleMayCommand reports whether a comment's author has a role that may
// command the queue. The association says who they are, not what they may do:
// a MEMBER is anyone in the organisation and a COLLABORATOR anyone invited,
// either of whom may only be able to read.
func (e *Executor) roleMayCommand(ctx context.Context, number domain.PullRequestNumber, event CommentEvent) (bool, error) {
	user := event.Comment.User.Login
	if !commands.Authorised(event.Comment.AuthorAssociation, roleAssociations) {
		return true, nil
	}
	permission, err := e.GitHub.Permission(ctx, user)
	if err != nil {
		return false, fmt.Errorf("reading %s's permission: %w", user, err)
	}
	if !slices.Contains(commandPermissions, permission) {
		slog.Warn("ignoring /queue from an author who cannot label a pull request", "entry", int(number),
			"user", user, "permission", permission)
		return false, nil
	}
	return true, nil
}

// applyLabelChange makes a command's change to the labels of one pull
// request or issue, reporting whether it changed any: labels added count as
// a change, labels removed only if it carried them (in a dry run, that they
// would be removed). why ends each write's description, to say what asked.
func (e *Executor) applyLabelChange(ctx context.Context, number domain.PullRequestNumber,
	change commands.LabelChange, why string,
) (bool, error) {
	changed := len(change.Add) > 0
	if changed {
		err := e.writeCommand(fmt.Sprintf("add labels %v to %s%s", change.Add, number, why), func() error {
			return e.GitHub.AddLabels(ctx, number, change.Add)
		})
		if err != nil {
			return false, err
		}
	}
	for _, label := range change.Remove {
		removed := e.DryRun
		err := e.writeCommand(fmt.Sprintf("remove label %s from %s%s", label, number, why), func() (err error) {
			removed, err = e.GitHub.RemoveLabel(ctx, number, label)
			return err
		})
		if err != nil {
			return false, err
		}
		changed = changed || removed
	}
	return changed, nil
}

// writeCommand makes one write of a command, or in a dry run logs it.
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
