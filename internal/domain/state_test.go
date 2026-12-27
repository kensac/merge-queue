package domain_test

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The Python implementation (v1.x) wrote these files. A repository switches
// to this one with work in flight, so they must read, and write back
// unchanged.
func TestAStateThePythonImplementationWroteRoundTripsByteForByte(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"testdata/python-state.json", "testdata/python-empty.json"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			state, err := domain.DecodeState(data)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := state.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(encoded, data) {
				t.Fatalf("re-encoded state differs:\n%s\nwant:\n%s", encoded, data)
			}
		})
	}
}

func TestTheDecodedPythonStateHasEveryField(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/python-state.json")
	if err != nil {
		t.Fatal(err)
	}
	state, err := domain.DecodeState(data)
	if err != nil {
		t.Fatal(err)
	}
	entry := state.Entries[12]
	if entry == nil || entry.Priority != 1 || *entry.SizeLimit != 2 || *entry.StatusComment != 3123456789 ||
		entry.StatusDigest != "0123456789abcdef" {
		t.Fatalf("entry = %+v", entry)
	}
	if state.Entries[15].SizeLimit != nil || state.Entries[15].StatusComment != nil {
		t.Fatalf("null fields were not read as unset: %+v", state.Entries[15])
	}
	batch := state.Batches[0]
	if state.NextBatchID != 8 || batch.ID != 7 || batch.Entries[0] != 12 ||
		batch.EntryCommits[3] != domain.CommitSHA(strings.Repeat("1", 40)) {
		t.Fatalf("batch = %+v", batch)
	}
	if state.BatchHolding(3) != batch || state.BatchHolding(15) != nil {
		t.Fatal("BatchHolding does not find the batch")
	}
}

// The state outlives the code that wrote it: the reconcile that replaced
// dispatched CI with batch pull requests found batches carrying `dispatched`
// and could not start (2026-11-29).
func TestFieldsAnotherVersionWroteAreIgnored(t *testing.T) {
	t.Parallel()
	data := `{"version": 1, "next_batch": 2, "entries": {"1": {"pr": 1, "head": "h", "enqueued_at": "t",
		"retired_field": true}}, "batches": [{"id": 1, "branch": "b", "base": "m", "head": "x", "prs": [1],
		"commits": {"1": "c"}, "created_at": "t", "dispatched": {"ci.yml": 1}}], "future": [1, 2]}`
	state, err := domain.DecodeState([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if state.Entries[1].QueuedHead != "h" || state.Batches[0].EntryCommits[1] != "c" {
		t.Fatalf("state = %+v", state)
	}
}

func TestAnUnknownStateVersionIsRefused(t *testing.T) {
	t.Parallel()
	for _, data := range []string{`{"version": 2}`, `{}`, `not json`} {
		if _, err := domain.DecodeState([]byte(data)); err == nil {
			t.Fatalf("decoded %s", data)
		}
	}
}

func TestAnEmptyStateEncodesItsListsAsEmpty(t *testing.T) {
	t.Parallel()
	encoded, err := domain.NewState().Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"batches\": [],\n  \"entries\": {},\n  \"next_batch\": 1,\n  \"version\": 1\n}\n"
	if string(encoded) != want {
		t.Fatalf("encoded = %q", encoded)
	}
}

// A batch's reruns are written only once there are any, so a state without
// them is byte for byte what v1 wrote, and v1 ignores them when there are.
func TestRerunsAreWrittenOnlyWhenThereAreAny(t *testing.T) {
	t.Parallel()
	state := domain.NewState()
	state.Batches = []*domain.Batch{{ID: 1, Entries: []domain.PullRequestNumber{1}}}
	encoded, _ := state.Encode()
	if strings.Contains(string(encoded), "reruns") {
		t.Fatalf("encoded = %s", encoded)
	}
	state.Batches[0].RerunChecks, state.Batches[0].Reruns = []domain.CheckRunID{5}, 1
	encoded, _ = state.Encode()
	decoded, err := domain.DecodeState(encoded)
	if err != nil || decoded.Batches[0].Attempt() != 2 {
		t.Fatalf("decoded = %+v, err = %v", decoded, err)
	}
}

// A state written before batches counted their reruns counts one for each
// cancelled check run rerun, as the queue that wrote it did, so a batch is
// never rerun past MaxRerunsPerBatch.
func TestAStateWithoutRerunAttemptsCountsItsRerunChecks(t *testing.T) {
	t.Parallel()
	decoded, err := domain.DecodeState([]byte(`{"version": 1, "next_batch": 2, "entries": {},
		"batches": [{"id": 1, "prs": [1], "reruns": [41, 43]}]}`))
	if err != nil || decoded.Batches[0].Reruns != 2 || decoded.Batches[0].Attempt() != 3 {
		t.Fatalf("decoded = %+v, err = %v", decoded.Batches[0], err)
	}
}

// The state branch is edited by hand at times: a null where a batch or an
// entry was is dropped, not a crash that stops every reconcile.
func TestANullBatchOrEntryIsDropped(t *testing.T) {
	t.Parallel()
	decoded, err := domain.DecodeState([]byte(`{"version": 1, "next_batch": 3, "entries": {"1": null,
		"2": {"pr": 2, "head": "h2"}}, "batches": [null, {"id": 2, "prs": [2], "reruns": [41]}, null]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Batches) != 1 || decoded.Batches[0].ID != 2 || decoded.Batches[0].Reruns != 1 {
		t.Fatalf("batches = %+v", decoded.Batches)
	}
	if queued := decoded.QueuedEntries(); len(queued) != 1 || queued[0] != 2 {
		t.Fatalf("entries = %v", queued)
	}
}

// A pull request that landed squashed is closed, not merged, so it can be
// reopened and land again: what is stacked on it adds to its newest landing.
func TestTheLandedHeadIsTheNewestLanding(t *testing.T) {
	t.Parallel()
	state := domain.NewState()
	state.Landed = []domain.LandedEntry{
		{PullRequest: 1, Head: "first"}, {PullRequest: 2, Head: "other"}, {PullRequest: 1, Head: "second"},
	}
	if head := state.LandedHead(1); head != "second" {
		t.Fatalf("landed head of #1 = %q", head)
	}
	if head := state.LandedHead(3); head != "" {
		t.Fatalf("landed head of #3, which did not land = %q", head)
	}
}

// Landed is bounded: one landing past MaxLanded drops the oldest, and what
// is stacked on that one can no longer be queued on its landed head.
func TestALandingPastTheBoundDropsTheOldestLanded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const landing = domain.MaxLanded + 1
	for n := 1; n <= domain.MaxLanded; n++ {
		f.state.Landed = append(f.state.Landed, domain.LandedEntry{
			PullRequest: domain.PullRequestNumber(n), Head: domain.CommitSHA(fmt.Sprintf("h%d", n)),
		})
	}
	f.queued(landing)
	f.batch(&passed, landing)
	plan, _ := f.plan()
	landed := plan.State.Landed
	if len(landed) != domain.MaxLanded || landed[0].PullRequest != 2 || landed[len(landed)-1].PullRequest != landing {
		t.Fatalf("landed holds %d, from %s to %s", len(landed), landed[0].PullRequest, landed[len(landed)-1].PullRequest)
	}
	if head := plan.State.LandedHead(1); head != "" {
		t.Fatalf("the oldest landing is still remembered, at %s", head)
	}
}
