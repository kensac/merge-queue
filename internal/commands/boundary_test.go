package commands_test

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/commands"
)

// Each case pins a part of Parse that could change without another test
// in the package failing.
func TestACommandIsReadPastLeadingBlankLinesAndByEveryWord(t *testing.T) {
	t.Parallel()
	cases := []struct {
		body string
		want commands.Command
	}{
		// A comment that opens with blank lines: its first line is the first
		// with text.
		{"\n\n/queue hotfix\nthanks", commands.Hotfix},
		{"/queue enqueue", commands.Enqueue},
		{"/queue unfreeze", commands.Unfreeze},
	}
	for _, tc := range cases {
		got, ok, err := commands.Parse(tc.body)
		if err != nil || !ok || got.Command != tc.want {
			t.Errorf("Parse(%q) = %q, %v, %v; want %q", tc.body, got, ok, err, tc.want)
		}
	}
}

// Freezing and unfreezing are the commands an issue takes: the freeze label
// goes on issues too. Every other command is about a pull request.
func TestOnlyFreezeAndUnfreezeApplyToAnIssue(t *testing.T) {
	t.Parallel()
	onIssues := map[commands.Command]bool{commands.Freeze: true, commands.Unfreeze: true}
	for _, command := range []commands.Command{
		commands.Enqueue, commands.Hotfix, commands.Dequeue, commands.Status, commands.Priority,
		commands.Freeze, commands.Unfreeze,
	} {
		if got := command.OnIssues(); got != onIssues[command] {
			t.Errorf("%s on an issue: %v, want %v", command, got, onIssues[command])
		}
	}
}
