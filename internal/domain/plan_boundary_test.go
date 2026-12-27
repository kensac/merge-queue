package domain_test

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The boundary scenarios are golden plans like the scenarios in
// plan_test.go, each found by mutating the planner by hand: flip one
// comparison, drop one condition or move one bound by one, and no other
// plan changed. Each pins the side of a decision that nothing else showed.
var boundaryScenarios = map[string]func(f *fixture){
	// Builds.
	"a stacked candidate left out with the one below it departs once, with it": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2)
		f.leftOut[1] = domain.LeftOut{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch in a.py"}
		f.leftOut[2] = domain.LeftOut{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch in a.py"}
	},
	"a build holding a stacked entry whose parent was left out forms no batch and is built again without it": func(f *fixture) {
		// #2's own change applies without #1's, so git applied it; but #2
		// left the queue with #1, and the candidate must not hold it.
		f.snapshot.Capacity = 2
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2, 3)
		f.leftOut[1] = domain.LeftOut{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch in a.py"}
	},
}

func TestBoundaryPlans(t *testing.T) {
	t.Parallel()
	for name, setUp := range boundaryScenarios {
		if _, taken := scenarios[name]; taken {
			t.Fatalf("%q is a scenario already: the two would share a golden plan", name)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			setUp(f)
			_, got := f.plan()
			golden(t, fileName(name), got)
		})
	}
}
