package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// FuzzDecodeState found this: an entry under one pull request's number that
// says it is another's (here #0, having no "pr") decoded, and the planner
// then panicked looking up the entry it had just ordered.
func TestAnEntryFiledUnderAnotherPullRequestIsRefused(t *testing.T) {
	t.Parallel()
	for data, want := range map[string]string{
		`{"version": 1, "entries": {"1": {}}}`:                        "the entry under 1 says it is #0",
		`{"version": 1, "entries": {"1": {"pr": 1}, "2": {"pr": 1}}}`: "the entry under 2 says it is #1",
	} {
		_, err := domain.DecodeState([]byte(data))
		if !errors.Is(err, domain.ErrStateCorrupt) || !strings.Contains(err.Error(), want) {
			t.Fatalf("DecodeState(%s) = %v, want ErrStateCorrupt saying %q", data, err, want)
		}
	}
}

// FuzzDecodeState found these too. A null where a batch should be was a nil
// dereference before the state had even decoded, and a batch holding no
// entry stayed in the chain: the dashboard panicked naming its lane, and
// had it "passed" the base would have been asked to fast-forward to no
// commit. Both are dropped, like a null entry.
func TestABatchThatHoldsNoEntryIsDropped(t *testing.T) {
	t.Parallel()
	state, err := domain.DecodeState([]byte(`{"version": 1, "entries": {"1": {"pr": 1}, "2": null},
		"batches": [null, {"id": 1, "base": "m"}, {"id": 2, "prs": []}, {"id": 3, "prs": [1]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Batches) != 1 || state.Batches[0].ID != 3 || len(state.Entries) != 1 {
		t.Fatalf("state = %+v", state)
	}
}

// oddStates are states the queue would not write but can work from.
// FuzzDecodeState starts from them.
var oddStates = []string{
	`{"version": 1, "entries": {}, "batches": [{"id": 1, "prs": []}]}`,
	`{"version": 1, "entries": {"1": {"pr": 1}}, "batches": [{"id": 1, "prs": [1, 2]}]}`,
	`{"version": 1, "entries": {"1": {"pr": 1}}, "batches": [{"id": 1, "prs": [1]}, {"id": 2, "prs": [1]}]}`,
	`{"version": 1, "entries": {"1": {"pr": 1}}, "batches": [{"id": 1, "prs": [1, 1]}]}`,
	`{"version": 1, "entries": {"1": {"pr": 1}}, "batches": [null, {"id": 1, "prs": [1]}]}`,
}
