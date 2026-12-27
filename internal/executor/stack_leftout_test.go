package executor_test

import (
	"slices"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// #2 conflicts with #1 ahead of it in their batch, and is left out of it;
// #3, stacked on #2, changes another file, so its own change applies without
// #2's. It is withdrawn with #2, and its change does not land: a batch's
// candidate holds the changes of its entries and no other.
func TestAStackedPullRequestWhoseParentIsLeftOutOfTheBatchDoesNotLand(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, map[string]string{"shared.txt": "one\n"}, label)
	second := w.openPullRequest(2, map[string]string{"shared.txt": "two\n"}, label)
	third := w.openStackedPullRequest(3, second, file("c.txt"), label)
	w.openPullRequest(4, file("d.txt"), label)
	w.settle(5)
	if landed := w.landed(); !slices.Equal(landed, []int{1, 4}) {
		t.Fatalf("landed %v", landed)
	}
	if w.contains(w.gh.Ref("main"), "c.txt") {
		t.Fatal("#3's change is on main, though #3 was withdrawn")
	}
	if third.State != "OPEN" {
		t.Fatalf("#3 is %s", third.State)
	}
	w.expectComment(3, "removed from the queue: "+string(domain.WithdrawnStackLeft))
	if branches := w.batchBranches(); len(branches) != 0 {
		t.Fatalf("batch branches left behind: %v", branches)
	}
}
