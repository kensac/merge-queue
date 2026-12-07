package model_test

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/internal/model"
)

// The Python implementation (v1.x) wrote these files. A repository switches
// to this one with work in flight, so they must read, and write back
// unchanged.
func TestAStateThePythonImplementationWroteRoundTripsByteForByte(t *testing.T) {
	for _, name := range []string{"testdata/python-state.json", "testdata/python-empty.json"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			state, err := model.Decode(data)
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
	data, err := os.ReadFile("testdata/python-state.json")
	if err != nil {
		t.Fatal(err)
	}
	state, err := model.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	entry := state.Entries[12]
	if entry == nil || entry.Priority != 1 || *entry.BatchLimit != 2 || *entry.CommentID != 3123456789 ||
		entry.StatusDigest != "0123456789abcdef" {
		t.Fatalf("entry = %+v", entry)
	}
	if state.Entries[15].BatchLimit != nil || state.Entries[15].CommentID != nil {
		t.Fatalf("null fields were not read as unset: %+v", state.Entries[15])
	}
	batch := state.Batches[0]
	if state.NextBatch != 8 || batch.ID != 7 || batch.PRs[0] != 12 || batch.Commits[3] != strings.Repeat("1", 40) {
		t.Fatalf("batch = %+v", batch)
	}
	if state.BatchOf(3) != batch || state.BatchOf(15) != nil {
		t.Fatal("BatchOf does not find the batch")
	}
}

// The state outlives the code that wrote it: the run that replaced
// dispatched CI with batch pull requests found batches carrying `dispatched`
// and could not start (2026-11-29).
func TestFieldsAnotherVersionWroteAreIgnored(t *testing.T) {
	data := `{"version": 1, "next_batch": 2, "entries": {"1": {"pr": 1, "head": "h", "enqueued_at": "t",
		"retired_field": true}}, "batches": [{"id": 1, "branch": "b", "base": "m", "head": "x", "prs": [1],
		"commits": {"1": "c"}, "created_at": "t", "dispatched": {"ci.yml": 1}}], "future": [1, 2]}`
	state, err := model.Decode([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if state.Entries[1].Head != "h" || state.Batches[0].Commits[1] != "c" {
		t.Fatalf("state = %+v", state)
	}
}

func TestAnUnknownStateVersionIsRefused(t *testing.T) {
	for _, data := range []string{`{"version": 2}`, `{}`, `not json`} {
		if _, err := model.Decode([]byte(data)); err == nil {
			t.Fatalf("decoded %s", data)
		}
	}
}

func TestAnEmptyStateEncodesItsListsAsEmpty(t *testing.T) {
	encoded, err := model.NewState().Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"batches\": [],\n  \"entries\": {},\n  \"next_batch\": 1,\n  \"version\": 1\n}\n"
	if string(encoded) != want {
		t.Fatalf("encoded = %q", encoded)
	}
}

func TestDescribeSaysWhatTheChecksAreDoing(t *testing.T) {
	cases := map[string]model.CheckReport{
		"all required checks passed": {Verdict: model.Success},
		"failed: a, b":               {Verdict: model.Failure, Failing: []string{"a", "b"}},
		"waiting on: c":              {Verdict: model.Pending, Pending: []string{"c"}},
	}
	for want, report := range cases {
		if got := report.Describe(); got != want {
			t.Fatalf("Describe() = %q, want %q", got, want)
		}
	}
}
