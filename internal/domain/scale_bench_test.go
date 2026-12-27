package domain_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The benchmarks plan whole reconciles of queues of 10, 100 and 1000
// entries, with everything on that makes the planner look entries up in each
// other: stacks, lanes, priority levels, a dashboard and several batches
// testing at once. A reconcile's cost should grow in step with the queue;
// one that grows with its square shows here as a hundredfold step between
// sizes. Run them with
//
//	go test ./internal/domain -run '^$' -bench Reconcile -benchmem
//
// and compare ns/op and allocs/op across the sizes.
var scaleSizes = []int{10, 100, 1000}

const (
	// scaleStackEvery and scaleStackDepth make every tenth pull request the
	// bottom of a stack of three, so three in ten entries are stacked.
	scaleStackEvery = 10
	scaleStackDepth = 3
	// scaleBatchSize is [capacity] max_batch_size and scaleCapacity the
	// batches testing at once: a busy queue's, and small enough that most
	// of a queue of 1000 waits, which is where the planner's work is.
	scaleBatchSize = 8
	scaleCapacity  = 6
	// scaleFilesPerPullRequest is how many files each pull request changes,
	// each matched against every lane's globs.
	scaleFilesPerPullRequest = 5
)

// scaleLanes are the [lanes] paths of the benchmark; a pull request under
// none of them is in no lane.
var scaleLanes = []struct {
	name, directory, glob string
}{
	{"backend", "services", "services/**"},
	{"frontend", "web", "web/**"},
	{"docs", "docs", "docs/**/*.md"},
	{"", "tools", ""},
}

func scaleSettings() domain.Settings {
	settings := domain.Settings{
		Base: "main", QueueLabel: "ready-to-merge", HotfixLabel: "ready-to-merge:hotfix",
		BatchBranchPrefix: "merge-queue/batch-", Ordering: "priority-fifo", Formation: "greedy",
		DeleteHeadBranch: true, MaxBatchSize: scaleBatchSize, BatchWait: time.Minute,
		Dashboard: true, DashboardLabel: "merge-queue:dashboard", FreezeLabel: "merge-queue:freeze",
		IsolateLabel: "merge-queue:isolate", IsolatePaths: []string{".github/**"},
		PriorityLevels: map[string]int{"high": 50, "low": -50}, PriorityLabelPrefix: "priority:",
		LanePaths: map[string][]string{},
	}
	for _, lane := range scaleLanes {
		if lane.name != "" {
			settings.LanePaths[lane.name] = []string{lane.glob}
		}
	}
	return settings
}

// scaleSnapshot is n open labelled pull requests, numbered from 1, their own
// checks passed. Each run of scaleStackEvery shares a lane and starts with a
// stack; some carry a priority label.
func scaleSnapshot(n int) *domain.Snapshot {
	snapshot := &domain.Snapshot{
		Repository: "o/r", Requirements: []domain.CheckRequirement{{Name: "check"}},
		PullRequests: map[domain.PullRequestNumber]*domain.PullRequest{}, BaseHead: "base",
		BatchVerdicts: map[domain.BatchID]domain.Verdict{}, OpenBatchPullRequests: map[domain.BranchName]bool{},
		BatchPullRequests: map[domain.BranchName]domain.PullRequestNumber{},
		Capacity:          scaleCapacity, CapacityReason: "benchmark", Now: "2026-01-01T01:00:00+00:00",
	}
	for number := 1; number <= n; number++ {
		group, inGroup := (number-1)/scaleStackEvery, (number-1)%scaleStackEvery
		lane := scaleLanes[group%len(scaleLanes)]
		pullRequest := &domain.PullRequest{
			Number: domain.PullRequestNumber(number), State: domain.PullRequestOpen,
			Head: domain.CommitSHA(fmt.Sprintf("h%d", number)), HeadBranch: domain.BranchName(fmt.Sprintf("branch-%d", number)),
			HeadRepository: "o/r", BaseBranch: "main", Labels: []domain.LabelName{"ready-to-merge"},
			Title: fmt.Sprintf("Change %d", number), Author: "someone", NodeID: fmt.Sprintf("PR_%d", number),
			OwnVerdict: domain.Verdict{Outcome: domain.Passed},
		}
		if inGroup > 0 && inGroup < scaleStackDepth {
			pullRequest.BaseBranch = domain.BranchName(fmt.Sprintf("branch-%d", number-1))
		}
		for file := range scaleFilesPerPullRequest {
			pullRequest.ChangedFiles = append(pullRequest.ChangedFiles,
				fmt.Sprintf("%s/package%d/file%d.md", lane.directory, number, file))
		}
		switch {
		case group%7 == 3:
			pullRequest.Labels = append(pullRequest.Labels, "priority:high")
		case group%11 == 5:
			pullRequest.Labels = append(pullRequest.Labels, "priority:low")
		}
		snapshot.PullRequests[pullRequest.Number] = pullRequest
	}
	return snapshot
}

// stepReconcile plans one reconcile the way the executor steps it: every
// landing goes through and every build applies every candidate.
func stepReconcile(planner *domain.Planner, state *domain.State, snapshot *domain.Snapshot) domain.Plan {
	r := planner.Begin(state, snapshot)
	r.AdmitAndWithdraw()
	for landing := r.NextLanding(); landing != nil; landing = r.NextLanding() {
		r.RecordLanding(true)
	}
	r.PreemptForHotfix()
	for build := r.NextBatch(); build != nil; build = r.NextBatch() {
		outcome := domain.BuildOutcome{
			Candidate:    domain.CommitSHA(fmt.Sprintf("b%d", build.Batch)),
			EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{},
		}
		for _, candidate := range build.Candidates {
			outcome.Applied = append(outcome.Applied, candidate.Entry)
			outcome.EntryCommits[candidate.Entry] = domain.CommitSHA(fmt.Sprintf("c%d", candidate.Entry))
		}
		r.RecordBatchBuilt(outcome)
	}
	return r.Finish()
}

// testingQueue is a queue of n entries after its first reconcile: every
// batch slot taken, the rest waiting, and a snapshot that shows the batches'
// pull requests open and their checks running.
func testingQueue(tb testing.TB, n int) (*domain.Planner, *domain.State, *domain.Snapshot) {
	tb.Helper()
	planner, err := domain.NewPlanner(scaleSettings())
	if err != nil {
		tb.Fatal(err)
	}
	snapshot := scaleSnapshot(n)
	state := stepReconcile(planner, domain.NewState(), snapshot).State
	if len(state.Entries) != n || len(state.Batches) == 0 {
		tb.Fatalf("the first reconcile queued %d of %d pull requests in %d batches", len(state.Entries), n, len(state.Batches))
	}
	running := domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"check"}}
	for _, batch := range state.Batches {
		snapshot.BatchVerdicts[batch.ID] = running
		snapshot.OpenBatchPullRequests[batch.Branch] = true
		snapshot.BatchBranches = append(snapshot.BatchBranches, batch.Branch)
	}
	return planner, state, snapshot
}

func benchmarkSizes(b *testing.B, run func(b *testing.B, n int)) {
	for _, n := range scaleSizes {
		b.Run(fmt.Sprintf("entries=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			run(b, n)
		})
	}
}

// BenchmarkReconcileAdmits plans the reconcile that finds every pull request
// newly labelled: it queues them all and forms the first batches.
func BenchmarkReconcileAdmits(b *testing.B) {
	benchmarkSizes(b, func(b *testing.B, n int) {
		planner, err := domain.NewPlanner(scaleSettings())
		if err != nil {
			b.Fatal(err)
		}
		state, snapshot := domain.NewState(), scaleSnapshot(n)
		for b.Loop() {
			stepReconcile(planner, state, snapshot)
		}
	})
}

// BenchmarkReconcileWaits plans the commonest reconcile: the batches are
// still testing, so nothing is decided and only the reports are checked.
func BenchmarkReconcileWaits(b *testing.B) {
	benchmarkSizes(b, func(b *testing.B, n int) {
		planner, state, snapshot := testingQueue(b, n)
		// The reports were written: only what changes is written again.
		state = stepReconcile(planner, state, snapshot).State
		for b.Loop() {
			stepReconcile(planner, state, snapshot)
		}
	})
}

// BenchmarkReconcileLands plans the reconcile that finds the first batch
// passed: it lands it, retargets what was stacked on its entries, forms the
// next batch and rewrites every position.
func BenchmarkReconcileLands(b *testing.B) {
	benchmarkSizes(b, func(b *testing.B, n int) {
		planner, state, snapshot := testingQueue(b, n)
		snapshot.BatchVerdicts[state.Batches[0].ID] = domain.Verdict{Outcome: domain.Passed}
		for b.Loop() {
			stepReconcile(planner, state, snapshot)
		}
	})
}

// BenchmarkReconcileWithdraws plans the reconcile that finds the bottom of
// the first stack closed: its batch and every batch built on it are
// abandoned, the stack above it is withdrawn, and the batches form again.
func BenchmarkReconcileWithdraws(b *testing.B) {
	benchmarkSizes(b, func(b *testing.B, n int) {
		planner, state, snapshot := testingQueue(b, n)
		closed := *snapshot.PullRequests[1]
		closed.State = domain.PullRequestClosed
		snapshot.PullRequests[1] = &closed
		for b.Loop() {
			stepReconcile(planner, state, snapshot)
		}
	})
}
