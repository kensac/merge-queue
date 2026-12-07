package commands_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/internal/commands"
	"github.com/kensac/merge-queue/internal/config"
)

func TestCommandsParseFromTheFirstLine(t *testing.T) {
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
	_, ok, err := commands.Parse("/queue launch")
	var unknown *commands.UnknownError
	if !ok || !errors.As(err, &unknown) || !strings.Contains(err.Error(), "/queue hotfix") {
		t.Fatalf("ok = %v, err = %v", ok, err)
	}
}

func TestCommandsOnlyChangeLabels(t *testing.T) {
	c := config.Default()
	if got := commands.Labels(commands.Enqueue, &c); !slices.Equal(got.Add, []string{c.Label}) {
		t.Fatalf("enqueue = %+v", got)
	}
	if got := commands.Labels(commands.Hotfix, &c); !slices.Equal(got.Add, []string{c.HotfixLabel}) {
		t.Fatalf("hotfix = %+v", got)
	}
	if got := commands.Labels(commands.Dequeue, &c); !slices.Equal(got.Remove, c.Labels()) {
		t.Fatalf("dequeue = %+v", got)
	}
	if got := commands.Labels(commands.Status, &c); len(got.Add)+len(got.Remove) != 0 {
		t.Fatalf("status = %+v", got)
	}
	if !commands.Authorised("owner", &c) || commands.Authorised("NONE", &c) {
		t.Fatal("authorisation is wrong")
	}
}
