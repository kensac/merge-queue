package gitrepo_test

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// A pull request's head is whatever commit object its author pushed: git
// refuses to make one with an empty author name, but takes one made by hand,
// and so does GitHub. Its entry commit is then the queue's own, rather than
// a build that fails for every entry in the batch, reconcile after reconcile.
func TestAHeadCommitWithNoAuthorNameStillBuilds(t *testing.T) {
	t.Parallel()
	for name, author := range map[string]string{
		"no name":          "author  <nobody@example.com> 1700000000 +0000",
		"a name of spaces": "author     <nobody@example.com> 1700000000 +0000",
		"only punctuation": "author .,;:'\" <nobody@example.com> 1700000000 +0000",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, heads := fixture(t)
			heads[1] = reauthored(t, r, 1, heads[1], author)
			result := build(t, r, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""))
			if len(result.order) != 2 {
				t.Fatalf("applied %v, skipped %+v", result.order, result.skipped)
			}
			if log := testutil.Git(t, r.Clone, "log", "-1", "--format=%s|%an", result.commits[1]); log != "Change 1 (#1)|"+gitrepo.Committer.Name {
				t.Fatalf("log = %q", log)
			}
		})
	}
}

// reauthored republishes a pull request's head with its author line
// replaced, written as an object so that git does not check the identity.
func reauthored(t *testing.T, r *testutil.Remote, number int, head, author string) string {
	t.Helper()
	lines := strings.Split(testutil.Git(t, r.Work, "cat-file", "commit", head), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "author ") {
			lines[i] = author
			break
		}
	}
	hash := exec.Command("git", "hash-object", "-t", "commit", "-w", "--stdin")
	hash.Dir = r.Work
	hash.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	hash.Stderr = os.Stderr
	output, err := hash.Output()
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(output))
	testutil.Git(t, r.Work, "push", "--quiet", "--force", r.Bare, commit+":refs/pull/"+strconv.Itoa(number)+"/head")
	return commit
}
