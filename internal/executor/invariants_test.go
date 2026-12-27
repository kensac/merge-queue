package executor_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
)

// The checks here are the invariants of docs/design.md that invariants() in
// harness_test.go did not see: the fake refuses what protection refuses, so
// a queue that asked for a landing it should not have asked for, or saved
// batches that do not chain, would still have left the base right.

// requiredChecks is every check the base requires: what protection and the
// rulesets report, or with neither the checks the configuration lists.
func (w *world) requiredChecks() []string {
	required := slices.Concat(w.gh.Protection, w.gh.Rules)
	if len(required) > 0 {
		return required
	}
	for _, name := range w.config.FallbackRequirements {
		required = append(required, string(name))
	}
	return required
}

// landingsWereAskedOnlyForPassedCandidates checks the second half of
// invariant 1: the queue checks the verdict itself before it asks GitHub to
// move the base. The fake, like protection, refuses a commit whose required
// checks have not passed, and the queue takes a refusal for a rule it cannot
// see and tries again later: so a landing asked for too early changes
// nothing on the base, and only the request shows it.
//
// A check only ever goes from failed to passed afterwards (a retry of a
// flake), never back, so a candidate that has not passed now had not passed
// when the queue asked.
func (w *world) landingsWereAskedOnlyForPassedCandidates() {
	w.t.Helper()
	base := "/repos/" + fakegithub.Repository + "/git/refs/heads/" + string(w.config.Base)
	required := w.requiredChecks()
	for _, call := range w.gh.Calls {
		if call.Method != http.MethodPatch || call.Path != base {
			continue
		}
		var request struct {
			SHA   string `json:"sha"`
			Force bool   `json:"force"`
		}
		if err := json.Unmarshal([]byte(call.Body), &request); err != nil {
			w.t.Fatalf("the queue's request to move the base is not JSON: %v\n%s", err, call.Body)
		}
		if request.Force {
			w.t.Fatalf("the queue asked to force the base to %.7s", request.SHA)
		}
		if len(required) == 0 || !w.gh.Passed(request.SHA, required...) {
			w.t.Fatalf("the queue asked to land %.7s, whose required checks %v had not passed", request.SHA, required)
		}
	}
}

// batchesFormAChain checks invariant 3 on the saved state: the first batch
// is built on the base head, and each later one on the candidate commit of
// the batch before it. A reconcile abandons a batch whose batch base is no
// longer that, so no saved state holds one.
//
// The state is written last, so one a stopped reconcile left behind may
// still hold the batches it landed: those the base already contains come
// first, and the chain goes on from the last of them.
func (w *world) batchesFormAChain() {
	w.t.Helper()
	baseHead := w.gh.Ref(string(w.config.Base))
	batches := w.state().Batches
	on := domain.CommitSHA(baseHead)
	for len(batches) > 0 && testutilOK(w.remote.Bare, "merge-base", "--is-ancestor", string(batches[0].Candidate), baseHead) == nil {
		on = batches[0].Candidate
		batches = batches[1:]
	}
	for _, batch := range batches {
		if batch.BatchBase != on {
			w.t.Fatalf("batch %d is built on %s, not on %s, the commit before it in the chain (the base head is %.7s)",
				batch.ID, batch.BatchBase.Short(), on.Short(), baseHead)
		}
		on = batch.Candidate
	}
}

// entriesAreInAtMostOneBatch checks invariant 4 on the saved state, and that
// a batch only holds entries: a pull request that left the queue left its
// batch with it.
func (w *world) entriesAreInAtMostOneBatch() {
	w.t.Helper()
	state := w.state()
	in := map[domain.PullRequestNumber]domain.BatchID{}
	for _, batch := range state.Batches {
		if len(batch.Entries) == 0 {
			w.t.Fatalf("batch %d holds no entry", batch.ID)
		}
		for _, number := range batch.Entries {
			if other, batched := in[number]; batched {
				w.t.Fatalf("#%d is in batch %d and in batch %d", number, other, batch.ID)
			}
			in[number] = batch.ID
			if state.Entries[number] == nil {
				w.t.Fatalf("batch %d holds #%d, which is not in the queue", batch.ID, number)
			}
			if batch.EntryCommits[number] == "" {
				w.t.Fatalf("batch %d holds #%d without an entry commit", batch.ID, number)
			}
		}
	}
}

// entriesLandedAtTheirHeads checks the second half of invariant 2: what
// landed for a pull request is the change of the head it has, which is the
// head it was queued at (a push withdraws it, and nothing pushes to a pull
// request that landed).
//
// A merged entry's commit has that head as its second parent. A squashed
// one's tree is what merging that head into the commit before it gives; where
// that merge conflicts the entry was stacked on one that landed squashed and
// whose files changed again since, and the check has nothing to compare.
func (w *world) entriesLandedAtTheirHeads() {
	w.t.Helper()
	main := string(w.config.Base)
	log, err := commandOutput(w.remote.Bare, "log", "--first-parent", "--format=%H %P%x00%s", w.remote.Base+".."+main)
	if err != nil {
		w.t.Fatal(err)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(log), "\n") {
		commits, subject, _ := strings.Cut(line, "\x00")
		number := landedNumber(subject)
		if number == "" {
			continue
		}
		landedPullRequest, _ := strconv.Atoi(number)
		pullRequest := w.gh.PullRequests[landedPullRequest]
		if pullRequest == nil {
			w.t.Fatalf("%q is on the base, and no pull request has that number", subject)
		}
		shas := strings.Fields(commits)
		entryCommit, parents := shas[0], shas[1:]
		if len(parents) > 1 {
			if parents[1] != pullRequest.Head {
				w.t.Fatalf("#%s landed merged at %.7s, and its head is %.7s", number, parents[1], pullRequest.Head)
			}
			continue
		}
		merged, err := commandOutput(w.remote.Bare, "merge-tree", "--write-tree", parents[0], pullRequest.Head)
		if err != nil {
			continue
		}
		landed, err := commandOutput(w.remote.Bare, "rev-parse", entryCommit+"^{tree}")
		if err != nil {
			w.t.Fatal(err)
		}
		if strings.TrimSpace(merged) != strings.TrimSpace(landed) {
			w.t.Fatalf("#%s landed as %.7s, which is not the change of its head %.7s:\n%s", number, entryCommit, pullRequest.Head,
				testOutput(w.t, w.remote.Bare, "diff", "--stat", strings.TrimSpace(merged), strings.TrimSpace(landed)))
		}
	}
}
