package gitrepo_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// fixture is a remote with four pull requests on its base: #1 adds a file,
// #2 and #3 both change shared.txt, #4 adds a workflow.
func fixture(t *testing.T) (*testutil.Remote, map[int]string) {
	r := testutil.NewRemote(t)
	heads := map[int]string{
		1: r.PullRequest(1, r.Base, map[string]string{"one.txt": "one\n"}),
		2: r.PullRequest(2, r.Base, map[string]string{"shared.txt": "two\n"}),
		3: r.PullRequest(3, r.Base, map[string]string{"shared.txt": "three\n"}),
		4: r.PullRequest(4, r.Base, map[string]string{".github/workflows/x.yml": "on: push\n"}),
	}
	return r, heads
}

func candidate(number int, heads map[int]string, body string) domain.BatchCandidate {
	return domain.BatchCandidate{
		Entry: domain.PullRequestNumber(number), Head: domain.CommitSHA(heads[number]),
		HeadBranch: domain.BranchName(fmt.Sprintf("feature-%d", number)),
		Title:      fmt.Sprintf("Change %d", number), Body: body,
	}
}

// stacked is the candidate of a pull request stacked on the entry whose
// queued head is on.
func stacked(number int, heads map[int]string, on string) domain.BatchCandidate {
	c := candidate(number, heads, "")
	c.StackedOn = domain.CommitSHA(on)
	return c
}

// filesOf is the paths a commit changes, one a line.
func filesOf(t *testing.T, r *testutil.Remote, commit string) string {
	t.Helper()
	return testutil.Git(t, r.Clone, "show", "--no-renames", "--name-status", "--format=", commit)
}

func build(t *testing.T, r *testutil.Remote, base string, workflows bool, candidates ...domain.BatchCandidate) built {
	t.Helper()
	return buildLanding(t, r, domain.SquashLanding, base, workflows, candidates...)
}

func buildLanding(t *testing.T, r *testutil.Remote, landing domain.LandingStyle, base string, workflows bool,
	candidates ...domain.BatchCandidate,
) built {
	t.Helper()
	outcome, err := gitrepo.New(r.Clone, workflows).BuildBatch(context.Background(), domain.BuildBatch{
		Batch: 1, Branch: "merge-queue/batch-1", BatchBase: domain.CommitSHA(base), Style: landing,
		Candidates: candidates,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := built{head: string(outcome.Candidate), commits: map[int]string{}, skipped: map[int]skip{}}
	for _, number := range outcome.Applied {
		result.order = append(result.order, int(number))
	}
	for number, commit := range outcome.EntryCommits {
		result.commits[int(number)] = string(commit)
	}
	for number, leftOut := range outcome.LeftOut {
		result.skipped[int(number)] = leftOut
	}
	return result
}

type built struct {
	head    string
	commits map[int]string
	order   []int
	skipped map[int]skip
}

type skip = domain.LeftOut

func TestEachPullRequestBecomesOneSquashedCommitWithItsTitle(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	result := build(t, r, r.Base, false, candidate(1, heads, "Why.\r\n\r\n# kept heading"), candidate(2, heads, ""))
	if !slices.Equal(result.order, []int{1, 2}) {
		t.Fatalf("order = %v", result.order)
	}
	log := testutil.Git(t, r.Clone, "log", "--format=%s|%an|%cn", r.Base+".."+result.head)
	if log != "Change 2 (#2)|Author|github-actions[bot]\nChange 1 (#1)|Author|github-actions[bot]" {
		t.Fatalf("log = %q", log)
	}
	if message := testutil.Git(t, r.Clone, "log", "-1", "--format=%B", result.commits[1]); message !=
		"Change 1 (#1)\n\nWhy.\n\n# kept heading" {
		t.Fatalf("message = %q", message)
	}
	if parent := testutil.Git(t, r.Clone, "rev-parse", result.commits[2]+"^"); parent != result.commits[1] {
		t.Fatalf("#2's parent is %s, not #1's commit", parent)
	}
}

// GitHub's squash credits the pull request's author; the queue has only the
// commits, and credits the author of the head commit. A suggestion a reviewer
// committed last makes the two differ, and this is the rule the queue keeps.
func TestASquashedEntryCommitIsAuthoredByItsHeadCommitsAuthor(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	r.PullRequest(1, r.Base, map[string]string{"one.txt": "one\n"})
	r.Write("one.txt", "one, as suggested\n")
	testutil.Git(t, r.Work, "commit", "--quiet", "--all", "--author=Reviewer <reviewer@example.com>", "-m", "apply a suggestion")
	heads := map[int]string{1: testutil.Git(t, r.Work, "rev-parse", "HEAD")}
	testutil.Git(t, r.Work, "push", "--quiet", "--force", r.Bare, heads[1]+":refs/pull/1/head")
	result := build(t, r, r.Base, false, candidate(1, heads, ""))
	if got := testutil.Git(t, r.Clone, "log", "-1", "--format=%an|%ae|%cn", result.commits[1]); got !=
		"Reviewer|reviewer@example.com|github-actions[bot]" {
		t.Fatalf("author and committer = %q", got)
	}
}

// A stacked entry's commit holds what its pull request adds to the one below
// it, and nothing else: here #1 gained a commit after #2 was built on it, so
// the two last shared #1's earlier head, and the change is taken from there.
func TestAStackedEntryCommitHoldsOnlyWhatItAddsToTheEntryBelow(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	below := r.PullRequest(1, r.Base, map[string]string{"one.txt": "one\n"})
	heads := map[int]string{2: r.PullRequest(2, below, map[string]string{"two.txt": "two\n"})}
	heads[1] = r.PullRequest(1, below, map[string]string{"extra.txt": "extra\n"})
	result := build(t, r, r.Base, false, candidate(1, heads, ""), stacked(2, heads, heads[1]))
	if !slices.Equal(result.order, []int{1, 2}) {
		t.Fatalf("order = %v, skipped = %+v", result.order, result.skipped)
	}
	if files := filesOf(t, r, result.commits[2]); files != "A\ttwo.txt" {
		t.Fatalf("#2's entry commit changes %q", files)
	}
	if files := testutil.Git(t, r.Clone, "ls-tree", "--name-only", result.head); files != "extra.txt\none.txt\nshared.txt\ntwo.txt" {
		t.Fatalf("the batch holds %q", files)
	}
}

// The entry below landed as a squash, a commit the stacked pull request's
// history does not contain. Merged whole, the stacked pull request would
// conflict with its own earlier half; its change alone applies.
func TestAStackedEntryAppliesOnceTheEntryBelowHasLandedSquashed(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	heads := map[int]string{1: r.PullRequest(1, r.Base, map[string]string{"one.txt": "one\n"})}
	heads[2] = r.PullRequest(2, heads[1], map[string]string{"one.txt": "one\ntwo\n"})
	landed := build(t, r, r.Base, false, candidate(1, heads, ""))
	if whole := build(t, r, landed.head, false, candidate(2, heads, "")); whole.skipped[2].Reason != domain.EvictedConflict {
		t.Fatalf("merged whole, #2 = %+v", whole)
	}
	result := build(t, r, landed.head, false, stacked(2, heads, heads[1]))
	if !slices.Equal(result.order, []int{2}) {
		t.Fatalf("order = %v, skipped = %+v", result.order, result.skipped)
	}
	if files := filesOf(t, r, result.commits[2]); files != "M\tone.txt" {
		t.Fatalf("#2's entry commit changes %q", files)
	}
	if got := testutil.Git(t, r.Clone, "show", result.head+":one.txt"); got != "one\ntwo" {
		t.Fatalf("one.txt = %q", got)
	}
}

func TestAStackedEntryThatConflictsIsLeftOutAndTheRestStillBuild(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	heads := map[int]string{1: r.PullRequest(1, r.Base, map[string]string{"one.txt": "one\n"})}
	heads[2] = r.PullRequest(2, heads[1], map[string]string{"shared.txt": "stacked\n"})
	heads[3] = r.PullRequest(3, r.Base, map[string]string{"three.txt": "three\n"})
	base := r.Advance(map[string]string{"shared.txt": "outside\n"})
	result := build(t, r, base, false, candidate(1, heads, ""), stacked(2, heads, heads[1]), candidate(3, heads, ""))
	if !slices.Equal(result.order, []int{1, 3}) {
		t.Fatalf("order = %v", result.order)
	}
	if want := (skip{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch in shared.txt"}); result.skipped[2] != want {
		t.Fatalf("skipped = %+v", result.skipped)
	}
	// What the pick left behind was taken back before #3 was applied.
	if files := filesOf(t, r, result.commits[3]); files != "A\tthree.txt" {
		t.Fatalf("#3's entry commit changes %q", files)
	}
	if got := testutil.Git(t, r.Clone, "show", result.head+":shared.txt"); got != "outside" {
		t.Fatalf("shared.txt = %q", got)
	}
}

func TestAStackedEntryWhoseChangeTheBatchAlreadyHoldsHasNoChanges(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	heads := map[int]string{1: r.PullRequest(1, r.Base, map[string]string{"one.txt": "one\n"})}
	heads[2] = r.PullRequest(2, heads[1], map[string]string{"two.txt": "two\n"})
	first := build(t, r, r.Base, false, candidate(1, heads, ""), stacked(2, heads, heads[1]))
	again := build(t, r, first.head, false, stacked(2, heads, heads[1]))
	if again.skipped[2].Reason != domain.EvictedNoChanges || len(again.commits) != 0 || again.head != first.head {
		t.Fatalf("again = %+v", again)
	}
}

func TestAConflictingPullRequestIsLeftOutAndTheRestStillBuild(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	result := build(t, r, r.Base, false, candidate(2, heads, ""), candidate(3, heads, ""), candidate(1, heads, ""))
	if !slices.Equal(result.order, []int{2, 1}) {
		t.Fatalf("order = %v", result.order)
	}
	want := skip{Reason: domain.EvictedConflict, Detail: "conflicts with pull requests ahead of it in this batch in shared.txt"}
	if result.skipped[3] != want {
		t.Fatalf("skipped = %+v", result.skipped)
	}
	if got := testutil.Git(t, r.Clone, "show", result.head+":shared.txt"); got != "two" {
		t.Fatalf("shared.txt = %q", got)
	}
}

// A pull request stacked on one left out is left out with it, down the
// stack, although its own change applies: the batch must not hold it ahead
// of the one it is stacked on.
func TestAPullRequestStackedOnOneLeftOutIsLeftOutToo(t *testing.T) {
	t.Parallel()
	for _, landing := range []domain.LandingStyle{domain.SquashLanding, domain.MergeLanding} {
		t.Run(string(landing), func(t *testing.T) {
			t.Parallel()
			r, heads := fixture(t)
			heads[5] = r.PullRequest(5, heads[3], map[string]string{"child.txt": "child\n"})
			heads[6] = r.PullRequest(6, heads[5], map[string]string{"grandchild.txt": "grandchild\n"})
			child, grandchild := candidate(5, heads, ""), candidate(6, heads, "")
			child.StackedOn, grandchild.StackedOn = domain.CommitSHA(heads[3]), domain.CommitSHA(heads[5])
			result := buildLanding(t, r, landing, r.Base, false,
				candidate(2, heads, ""), candidate(3, heads, ""), child, grandchild, candidate(1, heads, ""))
			if !slices.Equal(result.order, []int{2, 1}) {
				t.Fatalf("order = %v", result.order)
			}
			if result.skipped[3].Reason != domain.EvictedConflict {
				t.Fatalf("skipped = %+v", result.skipped)
			}
			if result.skipped[5] != (skip{Reason: domain.WithdrawnStackLeft, Detail: "it is stacked on #3"}) ||
				result.skipped[6] != (skip{Reason: domain.WithdrawnStackLeft, Detail: "it is stacked on #5"}) {
				t.Fatalf("skipped = %+v", result.skipped)
			}
			if files := testutil.Git(t, r.Clone, "ls-tree", "-r", "--name-only", result.head); strings.Contains(files, "child") {
				t.Fatalf("the candidate holds a change stacked on one left out:\n%s", files)
			}
		})
	}
}

func TestAConflictWithTheBaseItselfSaysSo(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	base := r.Advance(map[string]string{"shared.txt": "outside\n"})
	result := build(t, r, base, false, candidate(3, heads, ""))
	if want := (skip{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch in shared.txt"}); result.skipped[3] != want {
		t.Fatalf("skipped = %+v", result.skipped)
	}
}

// A batch base that is the candidate commit of a batch still testing is not
// the base branch: rebasing on the base branch would find no conflict, and
// requeueing would meet the same one.
func TestAConflictWithABatchAheadDoesNotBlameTheBaseBranch(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	ahead := build(t, r, r.Base, false, candidate(2, heads, ""))
	outcome, err := gitrepo.New(r.Clone, false).BuildBatch(context.Background(), domain.BuildBatch{
		Batch: 2, Branch: "merge-queue/batch-2", BatchBase: domain.CommitSHA(ahead.head), BaseHead: domain.CommitSHA(r.Base),
		Style: domain.SquashLanding, Candidates: []domain.BatchCandidate{candidate(3, heads, "")},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := skip{Reason: domain.EvictedConflict, Detail: "conflicts with pull requests in the batches ahead of it in shared.txt"}
	if outcome.LeftOut[3] != want {
		t.Fatalf("left out = %+v", outcome.LeftOut)
	}
}

func TestAWorkflowChangeNeedsATokenThatCanPushIt(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	refused := build(t, r, r.Base, false, candidate(4, heads, ""))
	if refused.skipped[4].Reason != domain.EvictedWorkflowChange || refused.head != r.Base ||
		refused.skipped[4].Detail != ".github/workflows/x.yml" {
		t.Fatalf("refused = %+v", refused)
	}
	if allowed := build(t, r, r.Base, true, candidate(4, heads, "")); !slices.Equal(allowed.order, []int{4}) {
		t.Fatalf("allowed = %+v", allowed)
	}
}

// Git quotes a name with bytes outside printable ASCII, and a space splits
// a list of names on whitespace: either way the name is read as it is.
func TestAWorkflowChangeIsFoundWhateverItsFileIsCalled(t *testing.T) {
	t.Parallel()
	for _, name := range []string{".github/workflows/d\u00e9ploy.yml", ".github/workflows/a b.yml"} {
		r := testutil.NewRemote(t)
		heads := map[int]string{1: r.PullRequest(1, r.Base, map[string]string{name: "on: push\n"})}
		refused := build(t, r, r.Base, false, candidate(1, heads, ""))
		if want := (skip{Reason: domain.EvictedWorkflowChange, Detail: name}); refused.skipped[1] != want {
			t.Errorf("%q: refused = %+v", name, refused)
		}
	}
}

// Git names a renamed file by its new path alone unless told not to, which
// would hide that the pull request takes a file out of the workflows.
func TestAWorkflowMovedOutOfItsDirectoryIsAWorkflowChange(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	const workflow = ".github/workflows/ci.yml"
	base := r.Advance(map[string]string{workflow: "on: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: make test\n"})
	testutil.Git(t, r.Work, "mv", workflow, "ci.yml")
	heads := map[int]string{1: r.Commit("move the workflow")}
	testutil.Git(t, r.Work, "push", "--quiet", r.Bare, heads[1]+":refs/pull/1/head")
	refused := build(t, r, base, false, candidate(1, heads, ""))
	if want := (skip{Reason: domain.EvictedWorkflowChange, Detail: workflow}); refused.skipped[1] != want {
		t.Fatalf("refused = %+v", refused)
	}
}

func TestAConflictNamesAFileWithASpaceWhole(t *testing.T) {
	t.Parallel()
	r := testutil.NewRemote(t)
	heads := map[int]string{
		1: r.PullRequest(1, r.Base, map[string]string{"a b.txt": "one\n"}),
		2: r.PullRequest(2, r.Base, map[string]string{"a b.txt": "two\n"}),
	}
	result := build(t, r, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""))
	want := skip{Reason: domain.EvictedConflict, Detail: "conflicts with pull requests ahead of it in this batch in a b.txt"}
	if result.skipped[2] != want {
		t.Fatalf("skipped = %+v", result.skipped)
	}
}

// The detail goes into a status comment, which GitHub bounds: past a number
// a person would read, the paths are counted, for a conflict and for a
// workflow change alike.
func TestADetailNamesSoManyPathsAndCountsTheRest(t *testing.T) {
	t.Parallel()
	const named, more = 20, 2
	ours, theirs, workflows := map[string]string{}, map[string]string{}, map[string]string{}
	var first []string
	for i := range named + more {
		name := fmt.Sprintf("file-%02d.txt", i)
		ours[name], theirs[name] = "ours\n", "theirs\n"
		workflows[".github/workflows/"+name] = "on: push\n"
		if i < named {
			first = append(first, name)
		}
	}
	r := testutil.NewRemote(t)
	heads := map[int]string{1: r.PullRequest(1, r.Base, ours), 2: r.PullRequest(2, r.Base, theirs), 3: r.PullRequest(3, r.Base, workflows)}
	result := build(t, r, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""), candidate(3, heads, ""))
	if want := "conflicts with pull requests ahead of it in this batch in " + strings.Join(first, ", ") + " and 2 more"; result.skipped[2].Detail != want {
		t.Errorf("conflict detail = %q", result.skipped[2].Detail)
	}
	if want := ".github/workflows/" + strings.Join(first, ", .github/workflows/") + " and 2 more"; result.skipped[3].Detail != want {
		t.Errorf("workflow detail = %q", result.skipped[3].Detail)
	}
}

func TestAPullRequestThatMovedSinceItWasQueuedIsLeftOut(t *testing.T) {
	t.Parallel()
	r, _ := fixture(t)
	stale := domain.BatchCandidate{Entry: 1, Head: domain.CommitSHA(r.Base), Title: "Change 1"}
	result := build(t, r, r.Base, false, stale)
	if result.skipped[1].Reason != domain.WithdrawnNewPush || !strings.HasPrefix(result.skipped[1].Detail, "queued at ") {
		t.Fatalf("skipped = %+v", result.skipped)
	}
}

func TestAPullRequestAlreadyOnTheBaseHasNoChanges(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	first := build(t, r, r.Base, false, candidate(1, heads, ""))
	again := build(t, r, first.head, false, candidate(1, heads, ""))
	if again.skipped[1].Reason != domain.EvictedNoChanges || len(again.commits) != 0 || again.head != first.head {
		t.Fatalf("again = %+v", again)
	}
}

func TestBuildingLeavesTheCheckoutUntouched(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	before := testutil.Git(t, r.Clone, "status", "--porcelain") + testutil.Git(t, r.Clone, "rev-parse", "HEAD")
	build(t, r, r.Base, false, candidate(1, heads, ""), candidate(3, heads, ""))
	after := testutil.Git(t, r.Clone, "status", "--porcelain") + testutil.Git(t, r.Clone, "rev-parse", "HEAD")
	if before != after {
		t.Fatalf("checkout changed: %q -> %q", before, after)
	}
	if worktrees := testutil.Git(t, r.Clone, "worktree", "list"); strings.Count(worktrees, "\n") != 0 {
		t.Fatalf("a worktree was left behind: %s", worktrees)
	}
}

// A hook in the clone (a runner's, or a setup step's) is code the build
// would run on every checkout, merge and commit. It runs none.
func TestBuildingRunsNoHookOfTheClone(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	hooks, marker := filepath.Join(r.Clone, ".git", "hooks"), filepath.Join(r.Clone, "hook-ran")
	script := "#!/bin/sh\necho ran >>'" + filepath.ToSlash(marker) + "'\n"
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, hook := range []string{"post-checkout", "post-merge", "prepare-commit-msg", "post-commit", "pre-push"} {
		if err := os.WriteFile(filepath.Join(hooks, hook), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, landing := range []domain.LandingStyle{domain.SquashLanding, domain.MergeLanding} {
		result := buildLanding(t, r, landing, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""))
		if !slices.Equal(result.order, []int{1, 2}) {
			t.Fatalf("%s: order = %v", landing, result.order)
		}
		if err := gitrepo.New(r.Clone, false).Push(context.Background(), domain.CommitSHA(result.head), "merge-queue/batch-1"); err != nil {
			t.Fatal(err)
		}
	}
	if ran, err := os.ReadFile(marker); err == nil {
		t.Fatalf("a hook ran: %s", ran)
	}
}

func TestABaseTheCloneDoesNotHaveIsFetched(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	moved := r.Advance(map[string]string{"other.txt": "x\n"})
	result := build(t, r, moved, false, candidate(1, heads, ""))
	if parent := testutil.Git(t, r.Clone, "rev-parse", result.head+"^"); parent != moved {
		t.Fatalf("built on %s, not %s", parent, moved)
	}
	if !slices.Equal(slices.Sorted(maps.Keys(result.commits)), []int{1}) {
		t.Fatalf("commits = %v", result.commits)
	}
}

func TestPushingSendsTheBatchToTheRemote(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	git := gitrepo.New(r.Clone, false)
	result := build(t, r, r.Base, false, candidate(1, heads, ""))
	if err := git.Push(context.Background(), domain.CommitSHA(result.head), "merge-queue/batch-1"); err != nil {
		t.Fatal(err)
	}
	if got := r.Ref("refs/heads/merge-queue/batch-1"); got != result.head {
		t.Fatalf("remote batch branch = %q", got)
	}
}

func TestAMessageTrimsTheTitleAndNormalisesLineEndings(t *testing.T) {
	t.Parallel()
	cases := map[string]domain.BatchCandidate{
		"Fix it (#7)\n":                 {Entry: 7, Title: "  Fix it "},
		"Fix it (#7)\n\nLine\n\nMore\n": {Entry: 7, Title: "Fix it", Body: "\r\nLine\r\n\r\nMore\r\n"},
	}
	for want, c := range cases {
		if got := gitrepo.EntryCommitMessage(c); got != want {
			t.Errorf("EntryCommitMessage(%+v) = %q, want %q", c, got, want)
		}
	}
}

func TestUnderTheMergeLandingEachPullRequestIsMergedWithItsOwnCommits(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	result := buildLanding(t, r, domain.MergeLanding, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""))
	if !slices.Equal(result.order, []int{1, 2}) {
		t.Fatalf("order = %v", result.order)
	}
	log := testutil.Git(t, r.Clone, "log", "--first-parent", "--format=%s|%cn", r.Base+".."+result.head)
	if log != "Merge pull request #2 from feature-2|github-actions[bot]\nMerge pull request #1 from feature-1|github-actions[bot]" {
		t.Fatalf("log = %q", log)
	}
	// The pull request's own commit is the merge's second parent, so once
	// the base holds it GitHub shows the pull request as merged.
	for number := range 2 {
		number++
		if parent := testutil.Git(t, r.Clone, "rev-parse", result.commits[number]+"^2"); parent != heads[number] {
			t.Fatalf("#%d's merge has %s as its second parent, not its head %s", number, parent, heads[number])
		}
	}
	if message := testutil.Git(t, r.Clone, "log", "-1", "--format=%B", result.commits[1]); message !=
		"Merge pull request #1 from feature-1\n\nChange 1" {
		t.Fatalf("message = %q", message)
	}
}

func TestUnderTheMergeLandingAConflictIsLeftOutAsUnderSquash(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	result := buildLanding(t, r, domain.MergeLanding, r.Base, false, candidate(2, heads, ""), candidate(3, heads, ""), candidate(1, heads, ""))
	if !slices.Equal(result.order, []int{2, 1}) {
		t.Fatalf("order = %v", result.order)
	}
	want := skip{Reason: domain.EvictedConflict, Detail: "conflicts with pull requests ahead of it in this batch in shared.txt"}
	if result.skipped[3] != want {
		t.Fatalf("skipped = %+v", result.skipped)
	}
}

func TestUnderTheMergeLandingAMergedPullRequestOrAWorkflowChangeIsLeftOut(t *testing.T) {
	t.Parallel()
	r, heads := fixture(t)
	first := buildLanding(t, r, domain.MergeLanding, r.Base, false, candidate(1, heads, ""))
	again := buildLanding(t, r, domain.MergeLanding, first.head, false, candidate(1, heads, ""), candidate(4, heads, ""))
	if again.skipped[1].Reason != domain.EvictedNoChanges || again.skipped[4].Reason != domain.EvictedWorkflowChange ||
		again.head != first.head {
		t.Fatalf("again = %+v", again)
	}
}
