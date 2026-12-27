//go:build unix

package gitrepo_test

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// Windows has no file names with a line break in them to check out.

// A path is any bytes but NUL. One with a line break in it would put text of
// its author's choosing at the start of a line of the run log, where the
// runner reads workflow commands, and of the status comment.
func TestAPathIsNamedOnOneLine(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	odd := "docs/a\n::error::b.txt"
	heads := map[int]string{
		1: r.PullRequest(1, r.Base, map[string]string{odd: "one\n"}),
		2: r.PullRequest(2, r.Base, map[string]string{odd: "two\n"}),
	}
	result := build(t, r, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""))
	want := skip{
		Reason: domain.EvictedConflict,
		Detail: `conflicts with pull requests ahead of it in this batch in "docs/a\n::error::b.txt"`,
	}
	if result.skipped[2] != want {
		t.Fatalf("skipped = %+v", result.skipped)
	}
}
