package domain_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

func limit(n int) *int { return &n }

func entryNumbers(entries []*domain.Entry) []domain.PullRequestNumber {
	out := make([]domain.PullRequestNumber, len(entries))
	for i, entry := range entries {
		out[i] = entry.PullRequest
	}
	return out
}

func TestGreedyStopsAtTheTightestSizeLimitWithoutReordering(t *testing.T) {
	t.Parallel()
	entries := []*domain.Entry{
		{PullRequest: 1, QueuedAt: "1"},
		{PullRequest: 2, QueuedAt: "2", SizeLimit: limit(2)},
		{PullRequest: 3, QueuedAt: "3"},
	}
	greedy, single := domain.Greedy{}, domain.Single{}
	if got := entryNumbers(greedy.Form(entries, 0)); !slices.Equal(got, []domain.PullRequestNumber{1, 2}) {
		t.Fatalf("greedy = %v", got)
	}
	if got := entryNumbers(greedy.Form(entries, 1)); !slices.Equal(got, []domain.PullRequestNumber{1}) {
		t.Fatalf("greedy bounded = %v", got)
	}
	if got := entryNumbers(single.Form(entries, 0)); !slices.Equal(got, []domain.PullRequestNumber{1}) {
		t.Fatalf("single = %v", got)
	}
	if got := single.Form(nil, 0); got != nil {
		t.Fatalf("single of nothing = %v", got)
	}
}

func TestPriorityThenFIFOOrdersByPriorityThenQueuedAt(t *testing.T) {
	t.Parallel()
	entries := []*domain.Entry{
		{PullRequest: 1, QueuedAt: "3"}, {PullRequest: 2, QueuedAt: "1"}, {PullRequest: 3, QueuedAt: "2", Priority: 1},
		{PullRequest: 4, QueuedAt: "1"},
	}
	priorityThenFIFO, fifo := domain.PriorityThenFIFO{}, domain.FIFO{}
	if got := entryNumbers(priorityThenFIFO.Order(entries)); !slices.Equal(got, []domain.PullRequestNumber{3, 2, 4, 1}) {
		t.Fatalf("priority-fifo = %v", got)
	}
	if got := entryNumbers(fifo.Order(entries)); !slices.Equal(got, []domain.PullRequestNumber{2, 4, 3, 1}) {
		t.Fatalf("fifo = %v", got)
	}
}

func TestAnUnknownPolicyNamesTheKnownOnes(t *testing.T) {
	t.Parallel()
	if _, err := domain.FormationNamed("nope"); err == nil || !strings.Contains(err.Error(), "greedy, single") {
		t.Fatalf("err = %v", err)
	}
	if _, err := domain.OrderingNamed("nope"); err == nil || !strings.Contains(err.Error(), "fifo, priority-fifo") {
		t.Fatalf("err = %v", err)
	}
	if _, err := domain.NewPlanner(domain.Settings{Ordering: "fifo", Formation: "nope"}); err == nil {
		t.Fatal("a planner was made with an unknown formation")
	}
}

func TestALandingStyleIsKnownByItsName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]domain.LandingStyle{"squash": domain.SquashLanding, "merge": domain.MergeLanding} {
		if style, err := domain.LandingStyleNamed(name); err != nil || style != want {
			t.Errorf("LandingStyleNamed(%q) = %q, %v", name, style, err)
		}
	}
	for _, name := range []string{"", "rebase", "Squash"} {
		if _, err := domain.LandingStyleNamed(name); err == nil || !strings.Contains(err.Error(), "known: merge, squash") {
			t.Errorf("LandingStyleNamed(%q) err = %v", name, err)
		}
	}
}
