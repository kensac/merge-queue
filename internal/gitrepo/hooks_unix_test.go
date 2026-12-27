//go:build unix

package gitrepo_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// Invariant 7: the queue never runs a pull request's code. Hooks are code,
// and where git looks for them is configuration: a checkout whose
// core.hooksPath is a path in the tree (as husky and lefthook set it) reads
// them from the throwaway worktree, which holds the pull request's files
// once it is applied.
func TestABuildRunsNoHooks(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	ran := filepath.Join(t.TempDir(), "ran")
	hook := "#!/bin/sh\necho \"$0\" >> '" + ran + "'\n"
	files := map[string]string{"change.txt": "one\n"}
	for _, name := range []string{
		"post-checkout", "post-merge", "pre-merge-commit", "prepare-commit-msg", "post-commit", "reference-transaction",
	} {
		files[".husky/"+name] = hook
	}
	// The hooks are executable in the pull request's commit.
	for path, content := range files {
		r.Write(path, content)
		if path != "change.txt" {
			if err := os.Chmod(filepath.Join(r.Work, path), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	heads := map[int]string{
		1: r.PullRequest(1, r.Base, nil),
		2: r.PullRequest(2, r.Base, map[string]string{"other.txt": "two\n"}),
	}
	testutil.Git(t, r.Clone, "config", "core.hooksPath", ".husky")

	for _, landing := range []domain.LandingStyle{domain.SquashLanding, domain.MergeLanding} {
		result := buildLanding(t, r, landing, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""))
		if !slices.Equal(result.order, []int{1, 2}) {
			t.Fatalf("%s: order = %v, skipped %+v", landing, result.order, result.skipped)
		}
		if hooks, err := os.ReadFile(ran); err == nil {
			t.Fatalf("%s: the build ran the pull request's hooks:\n%s", landing, hooks)
		}
	}
}
