package domain_test

import (
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The boundary scenarios are golden plans like the scenarios in
// plan_test.go, each found by mutating the planner by hand: flip one
// comparison, drop one condition or move one bound by one, and no other
// plan changed. Each pins the side of a decision that nothing else showed.
var boundaryScenarios = map[string]func(f *fixture){
	// The chain of batches.
	"a batch whose batch base is not the candidate before it is abandoned with those behind it": func(f *fixture) {
		f.snapshot.Capacity = 3
		f.queued(1, 2, 3)
		f.batch(&pending, 1)
		f.batch(&pending, 2).BatchBase = "elsewhere"
		f.batch(&pending, 3)
	},

	// Landing through the batch right behind: the nearest one that could.
	"a failed batch lands through the batch right behind it that passed": func(f *fixture) {
		f.settings.PendingFailureDepth = 1
		f.queued(1, 2)
		f.batch(&failed, 1)
		f.batch(&passed, 2)
	},
	"a batch still testing lands through the batch right behind it that passed": func(f *fixture) {
		f.settings.OptimisticLanding = true
		f.queued(1, 2)
		f.batch(&pending, 1)
		f.batch(&passed, 2)
	},
	"a failed batch waits for a batch within the depth that has no verdict yet": func(f *fixture) {
		f.settings.PendingFailureDepth = 1
		f.queued(1, 2)
		f.batch(&failed, 1)
		f.batch(nil, 2)
	},
	"a batch that failed past its retries and lands through a later one records its flake once": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.settings.PendingFailureDepth = 1
		f.queued(1, 2)
		batch := f.batch(&failedOnActions, 1)
		batch.Retries, batch.RetriedChecks, batch.FlakyCandidates = 1, []domain.CheckRunID{31}, []domain.CheckName{"check"}
		f.batch(&passed, 2)
	},

	// Head branches.
	"a landed pull request keeps its head branch when head branches are not deleted": func(f *fixture) {
		f.settings.DeleteHeadBranch = false
		f.queued(1)
		f.batch(&passed, 1)
	},
	"a landed pull request whose head branch is the base branch keeps it": func(f *fixture) {
		// main into branch-1, stacked on #1: landing it must not delete main.
		f.pullRequest(2, func(p *domain.PullRequest) { p.HeadBranch, p.BaseBranch = "main", "branch-1" })
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
	},
	"a pull request stacked on one that landed leaves its head branch when head branches are not deleted": func(f *fixture) {
		f.settings.DeleteHeadBranch = false
		f.pullRequest(1, func(p *domain.PullRequest) { p.State = domain.PullRequestClosed; p.Labels = nil })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.state.Landed = []domain.LandedEntry{{PullRequest: 1, Head: "h1"}}
	},

	// Reruns of cancelled checks.
	"a batch cancelled on its last rerun is rerun once more": func(f *fixture) {
		f.queued(1)
		verdict := cancelledBy("https://github.com/o/r/actions/runs/40/job/41")
		batch := f.batch(&verdict, 1)
		batch.RerunChecks, batch.Reruns = []domain.CheckRunID{1, 2}, domain.MaxRerunsPerBatch-1
	},
	"a batch past its reruns waits for the rerun that is going": func(f *fixture) {
		f.queued(1)
		verdict := cancelledBy("https://github.com/o/r/actions/runs/40/job/41")
		batch := f.batch(&verdict, 1)
		batch.RerunChecks, batch.Reruns = []domain.CheckRunID{1, 2, 41}, domain.MaxRerunsPerBatch
		f.going(40)
	},
	"a cancelled check whose workflow run is going holds back the attempt whatever the checks after it": func(f *fixture) {
		// a's workflow run has not completed; b's is the rerun GitHub
		// accepted; c could be rerun now, but one attempt reruns them all.
		f.requiring("a", "b", "c")
		f.queued(1)
		verdict := endedOnActions(domain.CheckCancelled, onActions{"a", 40, 41}, onActions{"b", 42, 43}, onActions{"c", 44, 45})
		batch := f.batch(&verdict, 1)
		batch.RerunChecks, batch.Reruns = []domain.CheckRunID{43}, 1
		f.going(40, 42)
	},

	// Failing fast.
	"a failed batch behind the first is retried before it is bisected": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1, 2, 3)
		f.batch(&pending, 1)
		f.batch(&failedOnActions, 2, 3)
	},
	"a failed batch behind the first waits for the batches within the depth": func(f *fixture) {
		f.settings.PendingFailureDepth = 1
		f.queued(1, 2, 3, 4)
		f.batch(&pending, 1)
		f.batch(&failed, 2, 3)
		f.batch(&pending, 4)
	},

	// Two check stages.
	"a cancelled second-stage check does not start the second stage": func(f *fixture) {
		f.settings.SecondStageChecks = []domain.CheckName{"e2e"}
		f.settings.SecondStageWorkflows = []string{"e2e.yml"}
		f.queued(1, 2)
		f.batch(&pending, 1)
		cancelled := endedOnActions(domain.CheckCancelled, onActions{"e2e", 50, 51})
		f.batch(&cancelled, 2)
	},

	// Hotfixes.
	"a waiting hotfix preempts only the batches behind one that carries a hotfix": func(f *fixture) {
		f.settings.HotfixPreempts = true
		f.snapshot.Capacity = 2
		f.queued(1, 2, 3)
		for _, n := range []domain.PullRequestNumber{1, 3} {
			f.snapshot.PullRequests[n].Labels = []domain.LabelName{"ready-to-merge:hotfix"}
		}
		f.batch(&pending, 1)
		f.batch(&pending, 2)
	},

	// Own checks.
	"own checks superseded before are not cancelled again when the entry is batched again": func(f *fixture) {
		f.settings.OwnChecks = domain.OwnChecksSupersede
		f.queued(1)
		f.state.Entries[1].OwnChecksSuperseded = true
		f.snapshot.PullRequests[1].OwnVerdict = failed
	},
	"an entry waiting for a batch is not told of its own checks when they are concurrent": func(f *fixture) {
		f.settings.OwnChecks = domain.OwnChecksConcurrent
		f.queued(1, 2)
		f.snapshot.PullRequests[2].OwnVerdict = pending
		f.batch(&pending, 1)
	},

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

	// Admission.
	"a closed pull request still carrying the queue label is not queued": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.State = domain.PullRequestClosed })
	},
	"a pull request whose title breaks an admission rule is evicted on arrival": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.Title = "Co-authored-by: a <b@c>" })
	},

	// Stacks.
	"a pull request stacked on a higher-numbered one labelled with it is queued behind it": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.BaseBranch = "branch-2" })
		f.pullRequest(2)
	},
	"two pull requests into each other's head branches are refused": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.BaseBranch = "branch-2" })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
	},
	"a pull request into a branch only a fork's pull request is from is not stacked on it": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.HeadRepository = "someone/fork" })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
	},
	"a pull request stacked on one reopened after it landed is refused": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.Labels = nil })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.state.Landed = []domain.LandedEntry{{PullRequest: 1, Head: "h1"}}
	},
	"a landing does not retarget a closed pull request stacked on it": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) {
			p.BaseBranch, p.State, p.Labels = "branch-1", domain.PullRequestClosed, nil
		})
		f.queued(1)
		f.batch(&passed, 1)
	},
	"under the merge landing a stack landing together is retargeted for GitHub to mark it merged": func(f *fixture) {
		f.settings.LandingStyle = domain.MergeLanding
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
	},
	"two entries stacked on one served after them both follow it": func(f *fixture) {
		for _, n := range []int{2, 3} {
			f.pullRequest(n, func(p *domain.PullRequest) {
				p.BaseBranch, p.Labels = "branch-1", []domain.LabelName{"ready-to-merge:hotfix"}
			})
		}
		f.queued(1, 2, 3)
	},

	// Freezes.
	"freezes read in another order are not announced again": func(f *fixture) {
		f.queued(1)
		f.state.Frozen = []domain.IssueNumber{3, 9}
		f.snapshot.Freezes = []domain.Freeze{{Issue: 9, Title: "Release 2.0 in progress"}, {Issue: 3, Title: "Incident"}}
	},
	"one of two freezes ending is not announced": func(f *fixture) {
		f.queued(1)
		f.state.Frozen = []domain.IssueNumber{3, 9}
		f.snapshot.Freezes = []domain.Freeze{{Issue: 9, Title: "Release 2.0 in progress"}}
	},

	// Bisection and the adaptive size.
	"bisection never loosens a size limit an entry already has": func(f *fixture) {
		f.queued(1, 2, 3, 4)
		f.state.Entries[1].SizeLimit = limit(1)
		f.batch(&failed, 1, 2, 3, 4)
	},
	"a failed batch of an odd size halves the adaptive size rounding down": func(f *fixture) {
		f.settings.AdaptiveBatchSize = true
		f.queued(1, 2, 3)
		f.batch(&failed, 1, 2, 3)
	},
	"a failed batch larger than the adaptive size does not raise it": func(f *fixture) {
		f.settings.AdaptiveBatchSize = true
		f.state.AdaptiveSize = limit(1)
		f.queued(1, 2, 3, 4, 5)
		f.batch(&failed, 1, 2, 3, 4, 5)
	},
	"the adaptive size is dropped once it has grown back to max batch size": func(f *fixture) {
		f.settings.AdaptiveBatchSize = true
		f.settings.MaxBatchSize = 2
		f.state.AdaptiveSize = limit(1)
		f.queued(1, 2, 3, 4)
		f.batch(&passed, 1)
	},
	"a max batch size below the adaptive size still bounds the batch": func(f *fixture) {
		f.settings.AdaptiveBatchSize = true
		f.settings.MaxBatchSize = 2
		f.state.AdaptiveSize = limit(3)
		f.queued(1, 2, 3, 4)
	},
	"an adaptive size left in the state is ignored once adaptive batching is off": func(f *fixture) {
		f.state.AdaptiveSize = limit(1)
		f.queued(1, 2, 3)
		f.batch(&passed, 1)
	},

	// Batching.
	"a batch stops before an entry whose size limit it would exceed": func(f *fixture) {
		f.queued(1, 2)
		f.state.Entries[2].SizeLimit = limit(1)
	},
	"a batch of several stops before an entry whose size limit it would exceed": func(f *fixture) {
		f.queued(1, 2, 3)
		f.state.Entries[3].SizeLimit = limit(2)
	},
	"a batch at max batch size does not wait though no other entry is ready": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.settings.MaxBatchSize = 2
		f.queued(1, 2)
	},
	"a batch forms once its oldest entry has waited whatever the order it is served in": func(f *fixture) {
		// #2 is served first, by its priority, but #1 has waited longest.
		f.settings.BatchWait = 10 * time.Minute
		f.settings.PriorityLevels = map[string]int{"high": 1}
		f.settings.PriorityLabelPrefix = "priority:"
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = append(f.snapshot.PullRequests[2].Labels, "priority:high")
		f.state.Entries[2].QueuedAt = "2026-01-01T00:05:00+00:00"
	},
	"a batch stopped by an isolated entry does not wait for more": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.settings.IsolateLabel = "merge-queue:isolate"
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = append(f.snapshot.PullRequests[2].Labels, "merge-queue:isolate")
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
