package gitrepo_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// hooks are the hooks git runs for what the queue does in its clone: adding
// a worktree, merging, cherry-picking, committing, resetting, fetching and
// pushing. --no-verify on the commit skips only pre-commit, pre-merge-commit
// and commit-msg.
var hooks = []string{
	"post-checkout", "pre-commit", "pre-merge-commit", "prepare-commit-msg", "commit-msg", "post-commit",
	"post-merge", "post-rewrite", "post-index-change", "reference-transaction", "pre-push", "pre-auto-gc",
}

// Invariant 7, as docs/design.md says it is kept: a build runs no hooks. The
// clone's hooks are the runner's, not a pull request's, but nothing the
// queue does should depend on what a runner's image or another step left in
// the clone, and a hook that fails or is slow would fail or stall a build.
func TestBuildingAndPushingRunNoHooks(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	heads[5] = r.PullRequest(5, heads[1], map[string]string{"five.txt": "five\n"})
	ran := filepath.Join(t.TempDir(), "ran")
	hooksDir := testutil.Git(t, r.Clone, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, hook := range hooks {
		script := "#!/bin/sh\necho " + hook + " >> '" + filepath.ToSlash(ran) + "'\n"
		if err := os.WriteFile(filepath.Join(hooksDir, hook), []byte(script), 0o755); err != nil { //nolint:gosec // a hook must be executable
			t.Fatal(err)
		}
	}
	stacked := candidate(5, heads, "")
	stacked.StackedOn = domain.CommitSHA(heads[1])
	for _, landing := range []domain.LandingStyle{domain.SquashLanding, domain.MergeLanding} {
		// #3 conflicts with #2, so the build also resets the worktree.
		result := buildLanding(t, r, landing, r.Base, false,
			candidate(1, heads, ""), stacked, candidate(2, heads, ""), candidate(3, heads, ""))
		if len(result.order) != 3 {
			t.Fatalf("%s: applied %v, left out %v", landing, result.order, result.skipped)
		}
		if err := gitrepo.New(r.Clone, false).Push(context.Background(), domain.CommitSHA(result.head),
			domain.BranchName("merge-queue/batch-"+string(landing))); err != nil {
			t.Fatal(err)
		}
	}
	if names, err := os.ReadFile(ran); err == nil {
		t.Fatalf("the queue's git ran the clone's hooks:\n%s", names)
	}
}
