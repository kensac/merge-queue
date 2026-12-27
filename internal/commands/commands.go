// Package commands translates comment commands into the labels that carry
// intent.
//
//	/queue            enqueue (adds the queue label)
//	/queue hotfix     enqueue at the front (adds the hotfix label)
//	/queue priority L enqueue at priority level L of [priority] levels, or
//	                  `none` to drop the priority (adds or removes its label)
//	/queue dequeue    leave the queue (removes both labels)
//	/queue status     refresh the status comment
//	/queue freeze     freeze the queue: it lands nothing while this issue or
//	                  pull request carries the freeze label
//	/queue unfreeze   remove the freeze label from this issue or pull request
//
// Some commands answer to other words too: `/queue enqueue` is `/queue`,
// `remove` and `cancel` are `dequeue`, and `thaw` is `unfreeze`. A reply
// names only the words above.
//
// Labels stay the single source of truth: a command only changes labels,
// outside the queue's concurrency group, and the reconcile it dispatches then
// handles the labels like any other.
package commands

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Command is one comment command.
type Command string

// The commands.
const (
	Enqueue Command = "enqueue"
	Hotfix  Command = "hotfix"
	Dequeue Command = "dequeue"
	Status  Command = "status"
	// Priority sets the priority level named by the invocation's Level.
	Priority Command = "priority"
	Freeze   Command = "freeze"
	Unfreeze Command = "unfreeze"
)

// Invocation is a parsed command: Level is the priority level that
// Priority names.
type Invocation struct {
	Command Command
	Level   string
}

// NoPriority is the level that removes a pull request's priority.
const NoPriority = "none"

var words = map[string]Command{
	"":         Enqueue,
	"enqueue":  Enqueue,
	"hotfix":   Hotfix,
	"dequeue":  Dequeue,
	"remove":   Dequeue,
	"cancel":   Dequeue,
	"status":   Status,
	"freeze":   Freeze,
	"unfreeze": Unfreeze,
	"thaw":     Unfreeze,
}

// OnIssues reports whether a command also applies to an issue, not only to
// a pull request.
func (c Command) OnIssues() bool { return c == Freeze || c == Unfreeze }

// UnknownError is a /queue command the queue does not know. Its text is the
// reply to post.
type UnknownError struct{ Argument string }

func (e *UnknownError) Error() string {
	return fmt.Sprintf("Unknown queue command `%s`. Use /queue, /queue hotfix, /queue priority <level>, /queue dequeue, /queue status, /queue freeze or /queue unfreeze.",
		echoed(e.Argument))
}

// maxEchoedArgument is how many characters of a commenter's word a reply
// shows back: enough to show a mistyped command or level whole. The word is
// as long as its writer likes, up to the 65536 characters GitHub allows a
// comment, and the reply is posted as the queue.
const maxEchoedArgument = 40

// echoed is a commenter's word as a reply shows it back inside a code span:
// cut to maxEchoedArgument characters, and with no backtick, which would
// close the span and let the rest of the word be rendered, a mention
// included.
func echoed(argument string) string {
	argument = strings.ReplaceAll(argument, "`", "'")
	if characters := []rune(argument); len(characters) > maxEchoedArgument {
		return string(characters[:maxEchoedArgument]) + "…"
	}
	return argument
}

// Parse is the command on the comment's first line; ok is false if the
// comment is not a command.
func Parse(body string) (invocation Invocation, ok bool, err error) {
	first, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	fields := strings.Fields(first)
	if len(fields) == 0 || strings.ToLower(fields[0]) != "/queue" {
		return Invocation{}, false, nil
	}
	argument := ""
	if len(fields) > 1 {
		argument = strings.ToLower(fields[1])
	}
	if argument == "priority" {
		level := ""
		if len(fields) > 2 {
			level = strings.ToLower(fields[2])
		}
		return Invocation{Command: Priority, Level: level}, true, nil
	}
	command, known := words[argument]
	if !known {
		return Invocation{}, true, &UnknownError{argument}
	}
	return Invocation{Command: command}, true, nil
}

// UnknownLevelError is /queue priority naming no configured level, or no
// level at all (Level is ""). Its text is the reply to post.
type UnknownLevelError struct {
	Level  string
	Levels []string
}

func (e *UnknownLevelError) Error() string {
	if len(e.Levels) == 0 {
		// "Use one of: none" would read as if `none` were a level to set.
		return "This queue has no priority levels: `[priority] levels` in its configuration names them. " +
			"`/queue hotfix` queues a pull request first."
	}
	known := strings.Join(append(slices.Clone(e.Levels), NoPriority), ", ")
	if e.Level == "" {
		return fmt.Sprintf("`/queue priority` needs a level. Use one of: %s.", known)
	}
	return fmt.Sprintf("Unknown priority `%s`. Use /queue priority with one of: %s.", echoed(e.Level), known)
}

// NotQueuedReply is the reply to /queue status on a pull request the saved
// state does not hold. A label is only an entry once a reconcile has seen
// it, so one just labelled is told to wait rather than to label it again.
func NotQueuedReply(queueLabel domain.LabelName) string {
	return fmt.Sprintf("This pull request is not in the queue. If it was just labelled, the next reconcile queues it; "+
		"otherwise label it `%s`, or comment `/queue`, to queue it.", queueLabel)
}

// LabelChange is what a command does to a pull request's labels.
type LabelChange struct {
	Add    []domain.LabelName
	Remove []domain.LabelName
}

// LabelChangeOf is the label change a command makes. A priority level it
// does not know is an *UnknownLevelError.
func LabelChangeOf(invocation Invocation, settings domain.Settings) (LabelChange, error) {
	if invocation.Command == Priority {
		return priorityChange(invocation.Level, settings)
	}
	return labelChange(invocation.Command, settings), nil
}

// priorityChange queues at a level: its label and the queue label on, every
// other level's label off. The level is matched without regard to case, as
// its label is, and its label is spelled as configured.
func priorityChange(level string, settings domain.Settings) (LabelChange, error) {
	levels := slices.Sorted(maps.Keys(settings.PriorityLevels))
	named := slices.IndexFunc(levels, func(name string) bool { return strings.EqualFold(name, level) })
	if named < 0 && level != NoPriority {
		return LabelChange{}, &UnknownLevelError{Level: level, Levels: levels}
	}
	change := LabelChange{Add: []domain.LabelName{settings.QueueLabel}}
	if named >= 0 {
		change.Add = append(change.Add, settings.PriorityLabel(levels[named]))
	}
	for _, label := range settings.PriorityLabels() {
		if !slices.Contains(change.Add, label) {
			change.Remove = append(change.Remove, label)
		}
	}
	return change, nil
}

func labelChange(command Command, settings domain.Settings) LabelChange {
	switch command {
	case Enqueue:
		return LabelChange{Add: []domain.LabelName{settings.QueueLabel}}
	case Hotfix:
		return LabelChange{Add: []domain.LabelName{settings.HotfixLabel}}
	case Dequeue:
		return LabelChange{Remove: settings.QueueLabels()}
	case Freeze:
		return LabelChange{Add: []domain.LabelName{settings.FreezeLabel}}
	case Unfreeze:
		return LabelChange{Remove: []domain.LabelName{settings.FreezeLabel}}
	}
	return LabelChange{}
}

// Authorised reports whether a comment author, by their association with
// the repository, may command the queue.
func Authorised(association string, associations []string) bool {
	return slices.Contains(associations, strings.ToUpper(association))
}
