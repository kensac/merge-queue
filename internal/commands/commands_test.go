package commands_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/commands"
	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
)

func TestCommandsParseFromTheFirstLine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		body string
		want commands.Command
		ok   bool
	}{
		{"/queue", commands.Enqueue, true},
		{"  /queue  \nthanks", commands.Enqueue, true},
		{"/QUEUE Hotfix", commands.Hotfix, true},
		{"/queue priority", commands.Priority, true},
		{"/queue dequeue", commands.Dequeue, true},
		{"/queue remove", commands.Dequeue, true},
		{"/queue cancel", commands.Dequeue, true},
		{"/queue status", commands.Status, true},
		{"/queue freeze release week", commands.Freeze, true},
		{"/queue thaw", commands.Unfreeze, true},
		{"looks good", "", false},
		{"", "", false},
		{"see /queue later", "", false},
		{"/queued", "", false},
	}
	for _, tc := range cases {
		got, ok, err := commands.Parse(tc.body)
		if err != nil || ok != tc.ok || got.Command != tc.want {
			t.Errorf("Parse(%q) = %q, %v, %v; want %q, %v", tc.body, got, ok, err, tc.want, tc.ok)
		}
	}
}

func TestAnUnknownCommandSaysWhatIsKnown(t *testing.T) {
	t.Parallel()
	_, ok, err := commands.Parse("/queue launch")
	var unknown *commands.UnknownError
	// The reply is what users see: its words are part of the interface.
	const reply = "Unknown queue command `launch`. Use /queue, /queue hotfix, /queue priority <level>, " +
		"/queue dequeue, /queue status, /queue freeze or /queue unfreeze."
	if !ok || !errors.As(err, &unknown) || err.Error() != reply {
		t.Fatalf("ok = %v, err = %v", ok, err)
	}
}

// The reply is posted as the queue, to whoever commented, so the word it
// shows back stays inside its code span, where a mention notifies no one,
// and is cut where it stopped being a mistyped command.
func TestAReplyShowsTheCommentersWordBackAsCodeAndInBrief(t *testing.T) {
	t.Parallel()
	_, _, err := commands.Parse("/queue `@org/team")
	if err == nil || !strings.HasPrefix(err.Error(), "Unknown queue command `'@org/team`. Use ") {
		t.Fatalf("err = %v", err)
	}
	_, _, err = commands.Parse("/queue " + strings.Repeat("é", 5000))
	if err == nil || !strings.HasPrefix(err.Error(), "Unknown queue command `"+strings.Repeat("é", 40)+"…`. Use ") {
		t.Fatalf("err = %v", err)
	}
	level := &commands.UnknownLevelError{Level: "``@x" + strings.Repeat("y", 100), Levels: []string{"high"}}
	if got, want := level.Error(), "Unknown priority `''@x"+strings.Repeat("y", 36)+"…`. Use /queue priority with one of: high, none."; got != want {
		t.Fatalf("reply = %q, want %q", got, want)
	}
}

func TestCommandsOnlyChangeLabels(t *testing.T) {
	t.Parallel()
	c := config.Default()
	if got := labelChange(t, commands.Invocation{Command: commands.Enqueue}, c.Settings); !slices.Equal(got.Add, []domain.LabelName{c.QueueLabel}) {
		t.Fatalf("enqueue = %+v", got)
	}
	if got := labelChange(t, commands.Invocation{Command: commands.Hotfix}, c.Settings); !slices.Equal(got.Add, []domain.LabelName{c.HotfixLabel}) {
		t.Fatalf("hotfix = %+v", got)
	}
	if got := labelChange(t, commands.Invocation{Command: commands.Dequeue}, c.Settings); !slices.Equal(got.Remove, c.QueueLabels()) {
		t.Fatalf("dequeue = %+v", got)
	}
	if got := labelChange(t, commands.Invocation{Command: commands.Freeze}, c.Settings); !slices.Equal(got.Add, []domain.LabelName{c.FreezeLabel}) {
		t.Fatalf("freeze = %+v", got)
	}
	if got := labelChange(t, commands.Invocation{Command: commands.Unfreeze}, c.Settings); !slices.Equal(got.Remove, []domain.LabelName{c.FreezeLabel}) {
		t.Fatalf("unfreeze = %+v", got)
	}
	if !commands.Freeze.OnIssues() || commands.Enqueue.OnIssues() {
		t.Fatal("only freezing applies to issues")
	}
	if got := labelChange(t, commands.Invocation{Command: commands.Status}, c.Settings); len(got.Add)+len(got.Remove) != 0 {
		t.Fatalf("status = %+v", got)
	}
	if !commands.Authorised("owner", c.CommandAssociations) || commands.Authorised("NONE", c.CommandAssociations) {
		t.Fatal("authorisation is wrong")
	}
}

func labelChange(t *testing.T, invocation commands.Invocation, settings domain.Settings) commands.LabelChange {
	t.Helper()
	change, err := commands.LabelChangeOf(invocation, settings)
	if err != nil {
		t.Fatal(err)
	}
	return change
}

func TestAPriorityCommandQueuesAtThatLevelAlone(t *testing.T) {
	t.Parallel()
	c := config.Default()
	c.PriorityLevels = map[string]int{"high": 2, "low": -1}
	c.PriorityLabelPrefix = "priority:"
	invocation, ok, err := commands.Parse("/queue priority HIGH")
	if !ok || err != nil || invocation != (commands.Invocation{Command: commands.Priority, Level: "high"}) {
		t.Fatalf("parse = %+v, %v, %v", invocation, ok, err)
	}
	got := labelChange(t, invocation, c.Settings)
	if !slices.Equal(got.Add, []domain.LabelName{"ready-to-merge", "priority:high"}) ||
		!slices.Equal(got.Remove, []domain.LabelName{"priority:low"}) {
		t.Fatalf("high = %+v", got)
	}
	none := labelChange(t, commands.Invocation{Command: commands.Priority, Level: "none"}, c.Settings)
	if !slices.Equal(none.Add, []domain.LabelName{"ready-to-merge"}) ||
		!slices.Equal(none.Remove, []domain.LabelName{"priority:high", "priority:low"}) {
		t.Fatalf("none = %+v", none)
	}
	_, err = commands.LabelChangeOf(commands.Invocation{Command: commands.Priority, Level: "urgent"}, c.Settings)
	var unknown *commands.UnknownLevelError
	if !errors.As(err, &unknown) || !strings.Contains(err.Error(), "high, low, none") {
		t.Fatalf("err = %v", err)
	}
}

// A level is matched without regard to case, as GitHub matches labels, and
// its label is spelled as configured.
func TestAPriorityLevelIsMatchedWithoutRegardToCase(t *testing.T) {
	t.Parallel()
	c := config.Default()
	c.PriorityLevels = map[string]int{"P0": 10, "Low": -1}
	invocation, _, err := commands.Parse("/queue priority p0")
	if err != nil {
		t.Fatal(err)
	}
	got := labelChange(t, invocation, c.Settings)
	if !slices.Equal(got.Add, []domain.LabelName{"ready-to-merge", "priority:P0"}) ||
		!slices.Equal(got.Remove, []domain.LabelName{"priority:Low"}) {
		t.Fatalf("p0 = %+v", got)
	}
}

// A bare /queue priority names no level: it is answered with the levels,
// not taken for a hotfix.
func TestAPriorityCommandWithoutALevelListsTheLevels(t *testing.T) {
	t.Parallel()
	c := config.Default()
	c.PriorityLevels = map[string]int{"high": 2}
	invocation, ok, err := commands.Parse("/queue priority")
	if !ok || err != nil || invocation != (commands.Invocation{Command: commands.Priority}) {
		t.Fatalf("parse = %+v, %v, %v", invocation, ok, err)
	}
	_, err = commands.LabelChangeOf(invocation, c.Settings)
	var unknown *commands.UnknownLevelError
	if !errors.As(err, &unknown) || err.Error() != "`/queue priority` needs a level. Use one of: high, none." {
		t.Fatalf("err = %v", err)
	}
}
