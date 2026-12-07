package lanecommand_test

import (
	"context"
	"slices"
	"strings"
	"testing"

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
