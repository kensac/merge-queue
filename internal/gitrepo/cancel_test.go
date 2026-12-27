package gitrepo_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// helperOutlives is how long, in seconds, the stand-in for a git helper holds
// git's output open: a run that ends sooner did not wait for it.
const helperOutlives = 60

// cancelOnceStarted is a context that ends once the file is there: once the
// stand-in for a helper runs, and so holds git's output.
func cancelOnceStarted(t *testing.T, started string) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return ctx
}

// A reconcile whose context ends while git runs (a fetch or a push waiting
// on the network, with git-remote-https holding git's output) gets its
// error once git is killed, not once the helper lets go, and the error says
// the context ended.
func TestAStoppedGitCommandReturnsThoughAHelperHoldsItsOutput(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for a git helper is a shell command")
	}
	r := testutil.NewRemote(t)
	repository := gitrepo.New(r.Clone, false)
	repository.WaitDelay = 100 * time.Millisecond
	helperStarted := filepath.Join(t.TempDir(), "started")
	ctx := cancelOnceStarted(t, helperStarted)
	started := time.Now()
	// git runs a ! alias with sh, which inherits git's output and outlives it.
	_, err := repository.Run(ctx, "", nil,
		"-c", "alias.helper=!touch '"+helperStarted+"'; sleep "+strconv.Itoa(helperOutlives)+"; true", "helper")
	if took := time.Since(started); took >= helperOutlives*time.Second {
		t.Fatalf("the run waited %s for the helper", took)
	}
	var failed *gitrepo.CommandError
	if !errors.As(err, &failed) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want a CommandError that is the context's end", err)
	}
	if !strings.Contains(err.Error(), context.Canceled.Error()) {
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

// A build stopped while git applies an entry fails with that, never taking
// the stopped merge for a conflict: a cancelled reconcile evicts no one.
func TestABuildStoppedWhileApplyingAnEntryDoesNotTakeItForAConflict(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the merge driver is a shell command")
	}
	r := testutil.NewRemote(t)
	heads := map[int]string{1: r.PullRequest(1, r.Base, map[string]string{"shared.txt": "one\n"})}
	base := r.Advance(map[string]string{"shared.txt": "outside\n"})
	// Both sides changed shared.txt, so git merges it with this driver.
	merging := filepath.Join(t.TempDir(), "merging")
	testutil.Git(t, r.Clone, "config", "merge.slow.driver", "touch '"+merging+"'; sleep "+strconv.Itoa(helperOutlives)+"; true")
	attributes := filepath.Join(r.Clone, ".git", "info", "attributes")
	if err := os.MkdirAll(filepath.Dir(attributes), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attributes, []byte("shared.txt merge=slow\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repository := gitrepo.New(r.Clone, false)
	repository.WaitDelay = 100 * time.Millisecond
	outcome, err := repository.BuildBatch(cancelOnceStarted(t, merging), domain.BuildBatch{
		Batch: 1, Branch: "merge-queue/batch-1", BatchBase: domain.CommitSHA(base),
		Style: domain.SquashLanding, Candidates: []domain.BatchCandidate{candidate(1, heads, "")},
	})
	if !errors.Is(err, context.Canceled) || len(outcome.LeftOut) != 0 || len(outcome.Applied) != 0 {
		t.Fatalf("outcome = %+v, err = %v", outcome, err)
	}
	for _, says := range []string{"batch 1", "git merge"} {
		if !strings.Contains(err.Error(), says) {
			t.Errorf("err = %v, which does not say %q", err, says)
		}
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
		"-c", "alias.helper=!(sleep "+strconv.Itoa(helperOutlives)+" &); echo done", "helper")
	if err != nil || output != "done" {
		t.Fatalf("output = %q, err = %v", output, err)
	}
	if took := time.Since(started); took >= helperOutlives*time.Second {
		t.Fatalf("the run waited %s for the helper", took)
	}
}
