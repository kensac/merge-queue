package lanecommand_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/lanecommand"
)

// A command stopped for taking too long says so and for how long it was
// given, not only that it was killed; one stopped because the reconcile was
// says that instead, and is not blamed for being slow.
func TestAStoppedCommandSaysWhatStoppedIt(t *testing.T) {
	t.Parallel()
	pullRequest := &domain.PullRequest{Number: 1}
	command := lanecommand.Command{Command: "sleep 30", Dir: t.TempDir()}

	const given = 500 * time.Millisecond
	_, err := command.LanesWithin(context.Background(), pullRequest, given)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a slow command: err = %v", err)
	}
	for _, says := range []string{"did not finish within " + given.String(), "#1"} {
		if !strings.Contains(err.Error(), says) {
			t.Errorf("a slow command: err = %v, which does not say %q", err, says)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(given, cancel)
	_, err = command.LanesOf(ctx, pullRequest)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("a cancelled reconcile: err = %v", err)
	}
}
