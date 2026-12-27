package domain_test

import (
	"bytes"
	"os"
	"slices"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The state file is JSON on a branch anyone who can push may edit, and it
// outlives the code that wrote it. Any text is either refused with an
// error, or decodes into a state the queue can work with: one that encodes,
// reads back as the same state, and that a reconcile can be planned from
// without a panic, whatever GitHub then says of its pull requests and
// batches. The plan it makes keeps an entry in at most one batch
// (invariant 4), and only batches entries the state holds.
func FuzzDecodeState(f *testing.F) {
	for _, name := range []string{"testdata/python-state.json", "testdata/python-empty.json"} {
		data, err := os.ReadFile(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data, uint64(0))
		f.Add(data, ^uint64(0))
	}
	f.Add([]byte(`{"version": 1}`), uint64(0))
	f.Add([]byte(`{"version": 2, "entries": {}}`), uint64(0))
	f.Add([]byte(`{"version": 1, "next_batch": 3, "entries": {"1": {"pr": 1, "head": "h1", "enqueued_at":
		"2026-01-01T00:00:00+00:00", "batch_limit": 1, "stacked_on_head": "h0"}, "2": null}, "batches": [{"id": 2,
		"branch": "merge-queue/batch-2", "base": "m", "head": "b2", "prs": [1], "commits": {"1": "c1"},
		"created_at": "2026-01-01T00:05:00+00:00", "reruns": [7], "retried": [8], "retries": 1,
		"retried_names": ["ci"], "second_stage": true, "why": "all 1 ready"}], "adaptive_size": 2,
		"history": [{"pr": 9, "kind": "landed", "at": "2026-01-01T00:00:00+00:00"}], "frozen": [4],
		"flakes": [{"check": "ci", "batch": 1, "prs": [9], "at": "2026-01-01T00:00:00+00:00"}],
		"landed": [{"pr": 9, "head": "h9"}]}`), uint64(5))
	for _, odd := range oddStates {
		f.Add([]byte(odd), uint64(0))
	}
	f.Fuzz(func(t *testing.T, data []byte, world uint64) {
		state, err := domain.DecodeState(data)
		if err != nil {
			return
		}
		encoded, err := state.Encode()
		if err != nil {
			t.Fatalf("a state that decoded does not encode: %v", err)
		}
		again, err := domain.DecodeState(encoded)
		if err != nil {
			t.Fatalf("the queue cannot read the state it wrote: %v\n%s", err, encoded)
		}
		if reencoded, _ := again.Encode(); !bytes.Equal(reencoded, encoded) {
			t.Fatalf("the state changes when read back:\n%s\nthen:\n%s", encoded, reencoded)
		}
		for _, settings := range fuzzedSettings() {
			plan := planFuzzed(t, settings, state, worldOf(state, world))
			if after, _ := state.Encode(); !bytes.Equal(after, encoded) {
				t.Fatal("planning changed the state it was given")
			}
			checkPlannedState(t, plan.State)
		}
	})
}

// fuzzedSettings are the settings a fuzzed state is planned under: the
// defaults, and every feature that reads more of the state and the
// snapshot at once.
func fuzzedSettings() []domain.Settings {
	plain := domain.Settings{
		Base: "main", QueueLabel: "ready-to-merge", HotfixLabel: "ready-to-merge:hotfix",
		BatchBranchPrefix: "merge-queue/batch-", FreezeLabel: "merge-queue:freeze",
		Ordering: "priority-fifo", Formation: "greedy",
	}
	busy := plain
	busy.LandingStyle = domain.MergeLanding
	busy.HotfixPreempts = true
	busy.AdaptiveBatchSize = true
	busy.OwnChecks = domain.OwnChecksSupersede
	busy.IsolateLabel = "isolate"
	busy.IsolatePaths = []string{"**/isolated/**"}
	busy.Dashboard, busy.DashboardLabel = true, "merge-queue:dashboard"
	busy.FailedCheckRetries = 1
	busy.SecondStageChecks, busy.SecondStageWorkflows = []domain.CheckName{"e2e"}, []string{"e2e.yml"}
	busy.OptimisticLanding = true
	busy.PendingFailureDepth = 1
	busy.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
	busy.PriorityLevels, busy.PriorityLabelPrefix = map[string]int{"high": 5}, "priority:"
	busy.DeleteHeadBranch = true
	busy.AfterLandingWorkflows = []string{"deploy.yml"}
	return []domain.Settings{plain, busy}
}

// worldBits deals out the bits of a fuzzed number, a few at a time, and
// starts over when they run out: each pull request and batch takes its own.
type worldBits struct {
	all, left uint64
	taken     int
}

func (w *worldBits) take(choices uint64) uint64 {
	if w.taken%wordBits == 0 {
		w.left = w.all
	}
	w.taken += bitsPerChoice
	choice := w.left % choices
	w.left >>= bitsPerChoice
	return choice
}

const (
	// wordBits is the size of the fuzzed number, and bitsPerChoice how many
	// of its bits one choice uses up: enough for the eight ways a pull
	// request can be.
	wordBits      = 64
	bitsPerChoice = 4
)

// worldOf is a snapshot for the state, as the executor would read one: it
// holds every pull request the state names, and what the bits say of each
// (open or closed, pushed to, unlabelled, failing, stacked) and of each
// batch (passed, failed, cancelled, pending, already on the base).
func worldOf(state *domain.State, world uint64) *domain.Snapshot {
	bits := &worldBits{all: world}
	passed := domain.Verdict{Outcome: domain.Passed}
	failed := domain.Verdict{Outcome: domain.Failed, Failed: []domain.CheckName{"ci"}, Newest: map[domain.CheckName]domain.Check{
		"ci": {Name: "ci", State: domain.CheckFailed, CheckRun: 11, Link: "https://github.com/o/r/actions/runs/5/job/6"},
	}}
	cancelled := domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"ci"}, Cancelled: []domain.CheckName{"ci"},
		Newest: map[domain.CheckName]domain.Check{
			"ci": {Name: "ci", State: domain.CheckCancelled, CheckRun: 12, Link: "https://github.com/o/r/actions/runs/7/job/8"},
		}}
	pending := domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"ci"}}
	snapshot := &domain.Snapshot{
		Repository:   "o/r",
		Requirements: []domain.CheckRequirement{{Name: "ci"}, {Name: "e2e"}},
		PullRequests: map[domain.PullRequestNumber]*domain.PullRequest{},
		BaseHead:     "m", BatchVerdicts: map[domain.BatchID]domain.Verdict{},
		WorkflowRunsGoing:     map[domain.WorkflowRunID]bool{5: bits.take(2) == 0},
		LandedBatches:         map[domain.BatchID]bool{},
		OpenBatchPullRequests: map[domain.BranchName]bool{},
		BatchPullRequests:     map[domain.BranchName]domain.PullRequestNumber{},
		Capacity:              int(bits.take(4)),
		Now:                   "2026-01-02T00:00:00+00:00",
	}
	if bits.take(4) == 0 {
		snapshot.Freezes = []domain.Freeze{{Issue: 99}}
	}
	named := map[domain.PullRequestNumber]domain.CommitSHA{}
	for number, entry := range state.Entries {
		named[number] = entry.QueuedHead
	}
	for _, batch := range state.Batches {
		for _, number := range batch.Entries {
			if _, queued := named[number]; !queued {
				named[number] = ""
			}
		}
	}
	// In ascending order, so the same bits always make the same world.
	numbers := make([]domain.PullRequestNumber, 0, len(named))
	for number := range named {
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	for i, number := range numbers {
		pullRequest := &domain.PullRequest{
			Number: number, State: domain.PullRequestOpen, Head: named[number], BaseBranch: "main",
			HeadBranch: domain.BranchName("branch-" + number.String()), Labels: []domain.LabelName{"ready-to-merge"},
			OwnVerdict: passed, ChangedFiles: []string{"web/a.txt"}, Title: "a | title", Author: "someone",
		}
		switch bits.take(8) {
		case 1:
			pullRequest.State = domain.PullRequestClosed
		case 2:
			pullRequest.Head = "pushed"
		case 3:
			pullRequest.Labels = nil
		case 4:
			pullRequest.OwnVerdict = failed
		case 5:
			pullRequest.Labels = []domain.LabelName{"Ready-To-Merge:Hotfix", "isolate", "priority:high"}
			pullRequest.ChangedFiles = []string{"api/isolated/b.txt", "web/c.txt"}
		case 6:
			if i > 0 {
				pullRequest.BaseBranch = snapshot.PullRequests[numbers[i-1]].HeadBranch
			}
		case 7:
			pullRequest.Draft, pullRequest.AutoMerge = true, true
		}
		snapshot.PullRequests[number] = pullRequest
	}
	for i, batch := range state.Batches {
		snapshot.BatchBranches = append(snapshot.BatchBranches, batch.Branch)
		switch bits.take(8) {
		case 0, 1:
			snapshot.BatchVerdicts[batch.ID] = passed
		case 2:
			snapshot.BatchVerdicts[batch.ID] = failed
		case 3:
			snapshot.BatchVerdicts[batch.ID] = cancelled
		case 4:
			snapshot.BatchVerdicts[batch.ID] = pending
			snapshot.OpenBatchPullRequests[batch.Branch] = true
			snapshot.BatchPullRequests[batch.Branch] = 1000
		case 5:
			if i == 0 {
				snapshot.LandedBatches[batch.ID] = true
			}
		case 6:
			if i == 0 {
				snapshot.BaseHead = batch.BatchBase
			}
		}
	}
	snapshot.BatchBranches = append(snapshot.BatchBranches, "merge-queue/batch-orphan")
	return snapshot
}

// planFuzzed plans one reconcile the way the executor steps it: every
// landing goes through, and every build applies its first candidate and
// leaves the rest out for a conflict.
func planFuzzed(t *testing.T, settings domain.Settings, state *domain.State, snapshot *domain.Snapshot) domain.Plan {
	t.Helper()
	planner, err := domain.NewPlanner(settings)
	if err != nil {
		t.Fatal(err)
	}
	r := planner.Begin(state, snapshot)
	r.AdmitAndWithdraw()
	for landing := r.NextLanding(); landing != nil; landing = r.NextLanding() {
		r.RecordLanding(true)
	}
	r.PreemptForHotfix()
	for build := r.NextBatch(); build != nil; build = r.NextBatch() {
		outcome := domain.BuildOutcome{
			Candidate:    build.BatchBase + "+",
			EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{},
			LeftOut:      map[domain.PullRequestNumber]domain.LeftOut{},
		}
		for i, candidate := range build.Candidates {
			if i > 0 {
				outcome.LeftOut[candidate.Entry] = domain.LeftOut{Reason: domain.EvictedConflict}
				continue
			}
			outcome.Applied = append(outcome.Applied, candidate.Entry)
			outcome.EntryCommits[candidate.Entry] = candidate.Head + "'"
		}
		r.RecordBatchBuilt(outcome)
	}
	plan := r.Finish()
	for _, action := range plan.Actions {
		_ = action.Describe()
	}
	for _, event := range plan.Events {
		_ = event.Describe()
	}
	return plan
}

// checkPlannedState checks what every plan promises of the state it leaves.
func checkPlannedState(t *testing.T, state *domain.State) {
	t.Helper()
	if _, err := state.Encode(); err != nil {
		t.Fatalf("the planned state does not encode: %v", err)
	}
	holder := map[domain.PullRequestNumber]domain.BatchID{}
	for _, batch := range state.Batches {
		if len(batch.Entries) == 0 {
			t.Fatalf("batch %d holds no entry", batch.ID)
		}
		for _, number := range batch.Entries {
			if state.Entries[number] == nil {
				t.Fatalf("batch %d holds %s, which is not queued", batch.ID, number)
			}
			if other, held := holder[number]; held {
				t.Fatalf("%s is in batches %d and %d", number, other, batch.ID)
			}
			holder[number] = batch.ID
		}
	}
}
