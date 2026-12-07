package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/kensac/merge-queue/internal/commands"
	"github.com/kensac/merge-queue/internal/github"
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

// HandleCommand applies the /queue command in an issue_comment event, if it
// is one.
//
// A command's intent is only in its event until it is a label, so this runs
// in a job outside the queue's concurrency group, where GitHub keeps one
// pending run and cancels the rest: a superseded run would lose it. Changing
// a label needs no serialising, and once it is a label any reconcile sees
// it. A label the workflow token changes starts no workflow, so a change
// dispatches workflow, the calling one, to reconcile it now rather than at
// the next scheduled run.
func HandleCommand(ctx context.Context, run *Context, event CommentEvent, workflow string) error {
	repo := run.Repo
	if event.Issue.PullRequest == nil {
		return nil
	}
	number := event.Issue.Number
	command, ok, err := commands.Parse(event.Comment.Body)
	var unknown *commands.UnknownError
	if errors.As(err, &unknown) {
		reply := unknown.Error()
		return repo.Write(fmt.Sprintf("reply to an unknown command on #%d", number), func() error {
			return repo.API.Post(ctx, repo.API.Repo(fmt.Sprintf("/issues/%d/comments", number)),
				map[string]string{"body": reply}, nil)
		})
	}
	if !ok {
		return nil
	}
	if !commands.Authorised(event.Comment.AuthorAssociation, run.Config) {
		slog.Warn("ignoring /queue from an author without write access",
			"user", event.Comment.User.Login, "association", event.Comment.AuthorAssociation)
		return nil
	}
	change := commands.Labels(command, run.Config)
	// Adding a label it already has changes nothing, so the add is not
	// filtered by the labels the event saw, which may be out of date.
	var remove []string
	for _, label := range event.Issue.Labels {
		if slices.Contains(change.Remove, label.Name) {
			remove = append(remove, label.Name)
		}
	}
	if err := repo.AddLabels(ctx, number, change.Add); err != nil {
		return err
	}
	if err := repo.RemoveLabels(ctx, number, remove); err != nil {
		return err
	}
	if command == commands.Status {
		if _, err := RefreshStatus(ctx, run, number); err != nil {
			return err
		}
	}
	err = repo.Write(fmt.Sprintf("acknowledge /queue %s on #%d", command, number), func() error {
		return repo.API.Post(ctx, repo.API.Repo(fmt.Sprintf("/issues/comments/%d/reactions", event.Comment.ID)),
			map[string]string{"content": "+1"}, nil)
	})
	if err != nil {
		return err
	}
	if len(change.Add) > 0 || len(remove) > 0 {
		return Dispatch(ctx, run, workflow)
	}
	return nil
}

// ErrNoWorkflow is a dispatch with no calling workflow to dispatch.
var ErrNoWorkflow = errors.New("cannot tell which workflow to dispatch: GITHUB_WORKFLOW_REF is not set")

// Dispatch starts a run of the calling workflow on the base. A dispatch made
// with the workflow token starts a run, unlike its pushes, pull requests and
// labels.
func Dispatch(ctx context.Context, run *Context, workflow string) error {
	if workflow == "" {
		return ErrNoWorkflow
	}
	repo := run.Repo
	return repo.Write("dispatch the next merge queue run of "+workflow, func() error {
		return repo.API.Post(ctx, repo.API.Repo("/actions/workflows/"+github.Quote(workflow)+"/dispatches"),
			map[string]string{"ref": run.Config.Base}, nil)
	})
}
