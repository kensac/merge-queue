// Package commands translates comment commands into the labels that carry
// intent.
//
//	/queue            enqueue (adds the queue label)
//	/queue hotfix     enqueue at the front (adds the hotfix label)
//	/queue dequeue    leave the queue (removes both labels); `remove` also works
//	/queue status     refresh the status comment
//
// Labels stay the single source of truth: a command only changes labels,
// outside the queue's concurrency group, and the reconcile it dispatches then
// handles the labels like any other.
package commands

import (
	"fmt"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/internal/domain"
)

// Command is one comment command.
type Command string

// The commands.
const (
	Enqueue Command = "enqueue"
	Hotfix  Command = "hotfix"
	Dequeue Command = "dequeue"
	Status  Command = "status"
)

var words = map[string]Command{
	"":         Enqueue,
	"enqueue":  Enqueue,
	"hotfix":   Hotfix,
	"priority": Hotfix,
	"dequeue":  Dequeue,
	"remove":   Dequeue,
	"cancel":   Dequeue,
	"status":   Status,
}

// UnknownError is a /queue command the queue does not know. Its text is the
// reply to post.
type UnknownError struct{ Argument string }

func (e *UnknownError) Error() string {
	return fmt.Sprintf("Unknown queue command `%s`. Use /queue, /queue hotfix, /queue dequeue or /queue status.",
		e.Argument)
}

// Parse is the command on the comment's first line; ok is false if the
// comment is not a command.
func Parse(body string) (command Command, ok bool, err error) {
	first, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	fields := strings.Fields(first)
	if len(fields) == 0 || strings.ToLower(fields[0]) != "/queue" {
		return "", false, nil
	}
	argument := ""
	if len(fields) > 1 {
		argument = strings.ToLower(fields[1])
	}
	command, known := words[argument]
	if !known {
		return "", true, &UnknownError{argument}
	}
	return command, true, nil
}

// LabelChange is what a command does to a pull request's labels.
type LabelChange struct {
	Add    []domain.LabelName
	Remove []domain.LabelName
}

// LabelChangeOf is the label change a command makes.
func LabelChangeOf(command Command, settings domain.Settings) LabelChange {
	switch command {
	case Enqueue:
		return LabelChange{Add: []domain.LabelName{settings.QueueLabel}}
	case Hotfix:
		return LabelChange{Add: []domain.LabelName{settings.HotfixLabel}}
	case Dequeue:
		return LabelChange{Remove: settings.QueueLabels()}
	}
	return LabelChange{}
}

// Authorised reports whether a comment author, by their association with
// the repository, may command the queue.
func Authorised(association string, associations []string) bool {
	return slices.Contains(associations, strings.ToUpper(association))
}
