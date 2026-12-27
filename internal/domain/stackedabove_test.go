package domain

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

// What the planner reads once a reconcile (who is stacked on whom, which
// batch holds which entry) must answer exactly as going through every pull
// request, entry and batch does, which is what the functions below still
// do: they are the definitions, kept here to check the planner against on
// snapshots made at random, with what real ones rarely hold (two pull
// requests from one head branch, forks sharing a branch name, a stack whose
// bottom is gone, a cycle).

// stackedOnByScan is stackedOn by definition: the lowest numbered other pull
// request of this repository whose head branch the pull request targets.
func stackedOnByScan(r *Reconciliation, pullRequest *PullRequest) PullRequestNumber {
	if pullRequest == nil || pullRequest.BaseBranch == r.settings.Base || r.retargeted[pullRequest.Number] != 0 {
		return 0
	}
	for _, number := range sortedNumbers(r.snapshot.PullRequests) {
		parent := r.snapshot.PullRequests[number]
		if number != pullRequest.Number && parent.HeadBranch == pullRequest.BaseBranch &&
			parent.HeadRepository == r.snapshot.Repository {
			return number
		}
	}
	return 0
}

// inStackOrderReadyByScan is inStackOrderReady by definition: each entry
// passed over is placed right after the one it waits for, those waiting for
// the same one in serving order.
func inStackOrderReadyByScan(r *Reconciliation, ordered []*Entry) []*Entry {
	placed := map[PullRequestNumber]bool{}
	var ready, waiting []*Entry
	var place func(entry *Entry)
	place = func(entry *Entry) {
		ready = append(ready, entry)
		placed[entry.PullRequest] = true
		for i := 0; i < len(waiting); i++ {
			if stackedOnByScan(r, r.snapshot.PullRequests[waiting[i].PullRequest]) == entry.PullRequest {
				next := waiting[i]
				waiting = slices.Delete(waiting, i, i+1)
				place(next)
				i = -1
			}
		}
	}
	for _, entry := range ordered {
		parent := stackedOnByScan(r, r.snapshot.PullRequests[entry.PullRequest])
		if parent == 0 || r.state.Entries[parent] == nil || placed[parent] || r.state.BatchHolding(parent) != nil {
			place(entry)
		} else {
			waiting = append(waiting, entry)
		}
	}
	return ready
}

// landed is the pull request a retargeted one was stacked on: any number, since
// only that there is one matters here.
const landed PullRequestNumber = 1

// randomStacks is a reconcile over count pull requests whose head and base
// branches are drawn from a few names, so that stacks, shared head branches
// and cycles all happen; some are from a fork, some retargeted, most are
// entries and some of those are batched.
func randomStacks(random *rand.Rand, count int) *Reconciliation {
	const repository, fork = "o/r", "fork/r"
	branch := func() BranchName { return BranchName(fmt.Sprintf("branch-%d", random.IntN(count))) }
	r := &Reconciliation{
		settings: Settings{Base: "main"},
		snapshot: &Snapshot{Repository: repository, PullRequests: map[PullRequestNumber]*PullRequest{}},
		state:    NewState(), retargeted: map[PullRequestNumber]PullRequestNumber{},
	}
	batch := &Batch{ID: 1}
	for number := PullRequestNumber(1); int(number) <= count; number++ {
		pullRequest := &PullRequest{
			Number: number, State: PullRequestOpen, HeadBranch: branch(), HeadRepository: repository, BaseBranch: "main",
		}
		// The odds below only need to make each case common in a snapshot
		// of a few dozen pull requests.
		if random.IntN(2) == 0 {
			pullRequest.BaseBranch = branch()
		}
		if random.IntN(8) == 0 {
			pullRequest.HeadRepository = fork
		}
		if random.IntN(10) == 0 {
			r.retargeted[number] = landed
		}
		r.snapshot.PullRequests[number] = pullRequest
		if random.IntN(5) > 0 {
			r.state.Entries[number] = &Entry{PullRequest: number, Priority: random.IntN(3)}
			if random.IntN(4) == 0 {
				batch.Entries = append(batch.Entries, number)
			}
		}
	}
	r.state.Batches = []*Batch{batch}
	return r
}

func TestStacksAndBatchesAreFoundAsGoingThroughEveryPullRequestFindsThem(t *testing.T) {
	t.Parallel()
	// Enough snapshots, of enough sizes, that each rare shape comes up many
	// times; the whole test takes a few milliseconds.
	const snapshots, largest = 300, 40
	for seed := range uint64(snapshots) {
		random := rand.New(rand.NewPCG(seed, seed))
		r := randomStacks(random, 1+random.IntN(largest))
		stacks := func() {
			above := map[PullRequestNumber][]PullRequestNumber{}
			for _, number := range sortedNumbers(r.snapshot.PullRequests) {
				pullRequest := r.snapshot.PullRequests[number]
				want := stackedOnByScan(r, pullRequest)
				if got := r.stackedOn(pullRequest); got != want {
					t.Fatalf("seed %d: %s is stacked on %s, but the planner says %s", seed, number, want, got)
				}
				if want != 0 {
					above[want] = append(above[want], number)
				}
			}
			for _, number := range sortedNumbers(r.snapshot.PullRequests) {
				if got := r.stackedAbove(number); !slices.Equal(got, above[number]) {
					t.Fatalf("seed %d: %v are stacked on %s, but the planner says %v", seed, above[number], number, got)
				}
			}
		}
		stacks()
		// A reconcile retargets pull requests as it lands what they are
		// stacked on, after it first asked who is stacked on whom.
		for _, number := range sortedNumbers(r.snapshot.PullRequests) {
			if random.IntN(4) == 0 {
				r.retargeted[number] = landed
			}
		}
		stacks()
		if got := r.stackedOn(nil); got != 0 {
			t.Fatalf("seed %d: a pull request the snapshot lacks is stacked on %s", seed, got)
		}

		var unbatched []*Entry
		holding := r.state.batchesByEntry()
		for _, number := range r.state.QueuedEntries() {
			if want := r.state.BatchHolding(number); holding[number] != want {
				t.Fatalf("seed %d: %s is in batch %v, but batchesByEntry says %v", seed, number, want, holding[number])
			}
			if holding[number] == nil {
				unbatched = append(unbatched, r.state.Entries[number])
			}
		}
		ordered := PriorityThenFIFO{}.Order(unbatched)
		want, got := entryNumbers(inStackOrderReadyByScan(r, ordered)), entryNumbers(r.inStackOrderReady(ordered, holding))
		if !slices.Equal(got, want) {
			t.Fatalf("seed %d: the ready entries in stack order are %v, but the planner places %v", seed, want, got)
		}
	}
}
