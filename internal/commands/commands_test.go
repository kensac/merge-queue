package commands_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/internal/commands"
	"github.com/kensac/merge-queue/internal/config"
	"github.com/kensac/merge-queue/internal/domain"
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
		{"/queue priority", commands.Hotfix, true},
		{"/queue dequeue", commands.Dequeue, true},
		{"/queue remove", commands.Dequeue, true},
		{"/queue cancel", commands.Dequeue, true},
		{"/queue status", commands.Status, true},
		{"looks good", "", false},
		{"", "", false},
		{"see /queue later", "", false},
		{"/queued", "", false},
	}
	for _, tc := range cases {
		got, ok, err := commands.Parse(tc.body)
		if err != nil || ok != tc.ok || got != tc.want {
			t.Errorf("Parse(%q) = %q, %v, %v; want %q, %v", tc.body, got, ok, err, tc.want, tc.ok)
		}
	}
}

func TestAnUnknownCommandSaysWhatIsKnown(t *testing.T) {
	t.Parallel()
	_, ok, err := commands.Parse("/queue launch")
	var unknown *commands.UnknownError
	if !ok || !errors.As(err, &unknown) || !strings.Contains(err.Error(), "/queue hotfix") {
		t.Fatalf("ok = %v, err = %v", ok, err)
	}
}

func TestCommandsOnlyChangeLabels(t *testing.T) {
	t.Parallel()
	c := config.Default()
	if got := commands.LabelChangeOf(commands.Enqueue, c.Settings); !slices.Equal(got.Add, []domain.LabelName{c.QueueLabel}) {
		t.Fatalf("enqueue = %+v", got)
	}
	if got := commands.LabelChangeOf(commands.Hotfix, c.Settings); !slices.Equal(got.Add, []domain.LabelName{c.HotfixLabel}) {
		t.Fatalf("hotfix = %+v", got)
	}
	if got := commands.LabelChangeOf(commands.Dequeue, c.Settings); !slices.Equal(got.Remove, c.QueueLabels()) {
		t.Fatalf("dequeue = %+v", got)
	}
	if got := commands.LabelChangeOf(commands.Status, c.Settings); len(got.Add)+len(got.Remove) != 0 {
		t.Fatalf("status = %+v", got)
	}
	if !commands.Authorised("owner", c.CommandAssociations) || commands.Authorised("NONE", c.CommandAssociations) {
		t.Fatal("authorisation is wrong")
	}
}
