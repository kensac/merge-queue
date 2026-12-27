package gitrepo_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// helperOutlives is how long the stand-in for a git helper holds git's
// output open: far longer than the test waits, so only the wait delay can
// end the run.
const helperOutlives = "60"

// A reconcile whose context ends while git runs (a fetch or a push waiting
// on the network, with git-remote-https holding git's output) gets its
// error once git is killed, not once the helper lets go, and the error says
// the context ended.
func TestAStoppedGitCommandReturnsThoughAHelperHoldsItsOutput(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for a git helper is a shell pipeline")
	}
	r := testutil.NewRemote(t)
	repository := gitrepo.New(r.Clone, false)
	repository.WaitDelay = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	// git runs a ! alias with sh, which here starts a child that inherits
	// git's output and outlives it.
	_, err := repository.Run(ctx, "", nil, "-c", "alias.helper=!sleep "+helperOutlives+" | cat", "helper")
	if took := time.Since(started); took > 20*time.Second {
		t.Fatalf("the run waited %s for the helper", took)
	}
	var failed *gitrepo.CommandError
	if !errors.As(err, &failed) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a CommandError that is the context's deadline", err)
	}
	if !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("the error does not say the context ended: %v", err)
	}
}

// A git command that fails by itself still says what git said, and keeps
// its exit status as the cause.
func TestAFailedGitCommandKeepsItsCause(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	_, err := gitrepo.New(r.Clone, false).Run(context.Background(), "", nil, "rev-parse", "--verify", "no-such-ref")
	var failed *gitrepo.CommandError
	if !errors.As(err, &failed) || failed.Err == nil || failed.Stderr == "" {
		t.Fatalf("err = %#v", err)
	}
	if want := "git rev-parse --verify no-such-ref failed: " + failed.Stderr; err.Error() != want {
		t.Fatalf("err = %q, want %q", err, want)
	}
}

// A build stopped part way is an error, never a batch without the entries
// git had not reached: a cancelled reconcile evicts no one.
func TestACancelledBuildLeavesNoEntryOut(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outcome, err := gitrepo.New(r.Clone, false).BuildBatch(ctx, domain.BuildBatch{
		Batch: 1, Branch: "merge-queue/batch-1", BatchBase: domain.CommitSHA(r.Base),
		Style: domain.SquashLanding, Candidates: []domain.BatchCandidate{candidate(1, heads, "")},
	})
	if !errors.Is(err, context.Canceled) || len(outcome.LeftOut) != 0 || len(outcome.Applied) != 0 {
		t.Fatalf("outcome = %+v, err = %v", outcome, err)
	}
	if !strings.Contains(err.Error(), "batch 1") {
		t.Fatalf("the error does not say which batch: %v", err)
	}
}

// A git that succeeded and left a helper holding its output (a credential
// cache, a maintenance run) succeeded: the run gives its output once the
// wait delay passes, neither waiting for the helper nor failing for it.
func TestAGitCommandThatSucceededIsNotFailedByAHelperItLeftBehind(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for a git helper is a shell command")
	}
	r := testutil.NewRemote(t)
	repository := gitrepo.New(r.Clone, false)
	repository.WaitDelay = 100 * time.Millisecond
	started := time.Now()
	output, err := repository.Run(context.Background(), "", nil,
		"-c", "alias.helper=!(sleep "+helperOutlives+" &); echo done", "helper")
	if err != nil || output != "done" {
		t.Fatalf("output = %q, err = %v", output, err)
	}
	if took := time.Since(started); took > 20*time.Second {
		t.Fatalf("the run waited %s for the helper", took)
	}
}
