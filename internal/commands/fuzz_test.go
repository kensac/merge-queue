package commands_test

import (
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/commands"
)

// Any comment is either not a command, a known command, or an unknown one
// with a reply; only a comment whose first line starts with /queue is one.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{"/queue", "/queue hotfix", " /QUEUE dequeue\nmore", "/queue nope", "hi /queue", "", "\n\n"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, body string) {
		invocation, ok, err := commands.Parse(body)
		command := invocation.Command
		first, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
		fields := strings.Fields(first)
		isCommand := len(fields) > 0 && strings.EqualFold(fields[0], "/queue")
		if ok != isCommand {
			t.Fatalf("Parse(%q) ok = %v", body, ok)
		}
		if !ok && (command != "" || err != nil) {
			t.Fatalf("Parse(%q) = %q, %v for a comment that is not a command", body, command, err)
		}
		if ok && (command == "") == (err == nil) {
			t.Fatalf("Parse(%q) = %q, %v: exactly one of a command or an error", body, command, err)
		}
		if err != nil && !strings.Contains(err.Error(), "/queue hotfix") {
			t.Fatalf("the reply to %q does not say what is known: %v", body, err)
		}
	})
}
