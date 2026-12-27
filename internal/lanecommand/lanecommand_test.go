package lanecommand_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/lanecommand"
)

func TestTheCommandNamesLanesFromTheChangedFiles(t *testing.T) {
	t.Parallel()
	command := lanecommand.Command{
		Command: `while read -r f; do case "$f" in web/*) echo web;; api/*) echo " api ";; esac; done; echo "pr$MERGE_QUEUE_PULL_REQUEST"`,
		Dir:     t.TempDir(),
	}
	lanes, err := command.LanesOf(context.Background(), &domain.PullRequest{
		Number: 7, ChangedFiles: []string{"web/a.ts", "api/b.go", "README.md"},
	})
	if err != nil || !slices.Equal(lanes, []string{"web", "api", "pr7"}) {
		t.Fatalf("lanes = %q, %v", lanes, err)
	}
}

func TestAFailingCommandSaysWhy(t *testing.T) {
	t.Parallel()
	for script, says := range map[string]string{
		"echo broken >&2; exit 3": "broken",
		"echo a+b":                "cannot hold +",
	} {
		_, err := lanecommand.Command{Command: script, Dir: t.TempDir()}.LanesOf(context.Background(),
			&domain.PullRequest{Number: 1})
		if err == nil || !strings.Contains(err.Error(), says) || !strings.Contains(err.Error(), "#1") {
			t.Errorf("%s: err = %v", script, err)
		}
	}
}

// The timeout bounds the command and everything it starts: a child still
// holding the output open does not keep the run going until it exits. How soon
// after the timeout the run ends is the machine's doing: a busy Windows runner
// takes seconds to start sh and to stop it, on top of the wait for the output.
func TestTheTimeoutStopsTheCommandsChildrenToo(t *testing.T) {
	t.Parallel()
	const child = 30 * time.Second
	sleep := fmt.Sprintf("sleep %d", int(child.Seconds()))
	for _, script := range []string{sleep + " | cat", sleep + "; echo x"} {
		t.Run(script, func(t *testing.T) {
			t.Parallel()
			started := time.Now()
			_, err := lanecommand.Command{Command: script, Dir: t.TempDir()}.LanesWithin(context.Background(),
				&domain.PullRequest{Number: 1}, 100*time.Millisecond)
			if took := time.Since(started); err == nil || took >= child {
				t.Fatalf("err = %v after %s", err, took)
			}
		})
	}
}

// A pull request that changes no file gives the command no line to read: an
// empty line would be a file with no name.
func TestNoChangedFilesIsNoInputLine(t *testing.T) {
	t.Parallel()
	command := lanecommand.Command{Command: `while read -r f; do echo "file:$f"; done; echo end`, Dir: t.TempDir()}
	lanes, err := command.LanesOf(context.Background(), &domain.PullRequest{Number: 7})
	if err != nil || !slices.Equal(lanes, []string{"end"}) {
		t.Fatalf("lanes = %q, %v", lanes, err)
	}
}
