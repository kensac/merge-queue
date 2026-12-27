package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

// StateVersion is the state file's format version. Version 1 is the Python
// implementation's (v1.x); everything added since is an optional field, which
// a version 1 reader ignores, so a repository can switch between the two
// with batches in flight.
const StateVersion = 1

// timeLayout is how the state records a time: RFC 3339 in UTC to the second,
// its offset written +00:00 as the Python implementation's isoformat wrote
// it, so the two write the same file.
const timeLayout = "2006-01-02T15:04:05+00:00"

// Timestamp is a time as the state records it (Snapshot.Now).
func Timestamp(t time.Time) string { return t.UTC().Format(timeLayout) }

// Entry is a pull request in the queue, pinned to its queued head.
//
// SizeLimit is set by bisection: an entry that was in a failed batch of n is
// retested in a batch of at most ceil(n/2), so a failure narrows to one entry
// in log2(n) rounds.
//
// The JSON names are the state file's, shared with v1.
type Entry struct {
	SizeLimit     *int              `json:"batch_limit"`
	StatusComment *CommentID        `json:"comment_id"`
	QueuedAt      string            `json:"enqueued_at"`
	QueuedHead    CommitSHA         `json:"head"`
	PullRequest   PullRequestNumber `json:"pr"`
	Priority      int               `json:"priority"`
	// StatusDigest is a digest of the status comment last written, so it is
	// rewritten only when its text changes.
	StatusDigest string `json:"status_digest"`
	// StackedOnHead is the head of the entry it was stacked on when it was
	// queued: its own change is what it adds to that, even once that entry
	// has landed squashed.
	StackedOnHead CommitSHA `json:"stacked_on_head,omitempty"`
	// OwnChecksSuperseded: the entry was batched under [batching]
	// own_checks = "supersede", which cancelled its own checks on its queued
	// head, so they no longer say anything about it; its batches do.
	OwnChecksSuperseded bool `json:"own_checks_superseded,omitempty"`
}

// Batch is entries tested together, on a batch branch built on a batch base.
type Batch struct {
	BatchBase    CommitSHA                       `json:"base"`
	Branch       BranchName                      `json:"branch"`
	EntryCommits map[PullRequestNumber]CommitSHA `json:"commits"`
	CreatedAt    string                          `json:"created_at"`
	// Candidate is the batch's last commit: what the base branch
	// fast-forwards to if the batch passes.
	Candidate CommitSHA           `json:"head"`
	ID        BatchID             `json:"id"`
	Entries   []PullRequestNumber `json:"prs"`
	// RerunChecks are the cancelled check runs the queue asked to rerun,
	// and Reruns the attempts it started for them (at most
	// MaxRerunsPerBatch): one each time it found cancelled check runs it
	// had not rerun, however many workflow runs that reran. A check run
	// seen again while its workflow run is going waits for its rerun's
	// checks; seen again once that run completed, GitHub did not start the
	// rerun, and a new attempt reruns it again.
	RerunChecks []CheckRunID `json:"reruns,omitempty"`
	Reruns      int          `json:"rerun_attempts,omitempty"`
	// RetriedChecks are the failed check runs rerun in case they are flaky
	// ([checks] retries), and Retries the attempts started for them, which
	// the retries bound. A check run seen again is treated as with
	// RerunChecks.
	RetriedChecks []CheckRunID `json:"retried,omitempty"`
	Retries       int          `json:"retries,omitempty"`
	// FlakyCandidates are the names of the checks retried: if the batch
	// then passes, each was flaky.
	FlakyCandidates []CheckName `json:"retried_names,omitempty"`
	// SecondStage: the second-stage workflows were dispatched on the batch.
	SecondStage bool `json:"second_stage,omitempty"`
	// Why says why the batch holds the entries it holds.
	Why string `json:"why,omitempty"`
}

// Holds reports whether the batch holds the entry.
func (b *Batch) Holds(entry PullRequestNumber) bool { return slices.Contains(b.Entries, entry) }

// Attempt is the batch's current attempt: 1, and one more for each rerun
// and each retry.
func (b *Batch) Attempt() int { return 1 + b.Reruns + b.Retries }

// State is what the queue persists between reconciles.
type State struct {
	Version     int                          `json:"version"`
	NextBatchID BatchID                      `json:"next_batch"`
	Entries     map[PullRequestNumber]*Entry `json:"entries"`
	Batches     []*Batch                     `json:"batches"`
	// AdaptiveSize is the adaptive batch size bound, when one applies.
	AdaptiveSize *int `json:"adaptive_size,omitempty"`
	// History is how the most recent entries left (at most MaxHistory, see
	// minHistory and historyWindow for which), for analytics.
	History []Exit `json:"history,omitempty"`
	// Frozen are the issues freezing the queue when it was last reconciled.
	Frozen []IssueNumber `json:"frozen,omitempty"`
	// DashboardDigest is a digest of the dashboard issue last written, its
	// times left out; DashboardTimesDigest with them, and DashboardWrittenAt
	// when it was written.
	DashboardDigest      string `json:"dashboard_digest,omitempty"`
	DashboardTimesDigest string `json:"dashboard_times_digest,omitempty"`
	DashboardWrittenAt   string `json:"dashboard_written_at,omitempty"`
	// Flakes are the most recent flaky checks (at most MaxFlakes, see
	// minFlakes for which): checks that failed on a batch and passed when
	// rerun.
	Flakes []Flake `json:"flakes,omitempty"`
	// Landed are the most recent entries to land (at most MaxLanded), for
	// pull requests stacked on them that are queued later.
	Landed []LandedEntry `json:"landed,omitempty"`
}

// LandedEntry is an entry that landed, at the head it landed.
type LandedEntry struct {
	PullRequest PullRequestNumber `json:"pr"`
	Head        CommitSHA         `json:"head"`
}

// Flake is a check that failed on a batch's candidate and passed when the
// queue reran it.
type Flake struct {
	Check   CheckName           `json:"check"`
	Batch   BatchID             `json:"batch"`
	Entries []PullRequestNumber `json:"prs"`
	At      string              `json:"at"`
}

// minFlakes is how many flakes State.Flakes keeps however old they are;
// past it, a flake is kept while the analytics still count it (it is within
// AnalyticsWindow), so a week with more is counted whole.
const minFlakes = 200

// MaxFlakes bounds State.Flakes, for the size of the state (see MaxHistory).
// A flake takes a batch that landed after a retry, so this many in a week
// is far more than a queue that lands anything produces.
const MaxFlakes = 2 * minFlakes

// MaxLanded bounds State.Landed, oldest dropped first. Like MaxFlakes it is a
// chosen bound on the state file's size. It has to cover the landings
// between an entry landing and a pull request stacked on it being queued:
// past it LandedHead forgets the entry, and the stacked pull request is
// refused as stacked on one that is not queued, until it is pointed at the
// base by hand.
const MaxLanded = 100

// LandedHead is the head an entry landed at, or "" if it is not among the
// most recent to land. One that landed more than once (reopened after it
// landed squashed) answers with its newest landing: that is what the base
// holds.
func (s *State) LandedHead(number PullRequestNumber) CommitSHA {
	for _, landed := range slices.Backward(s.Landed) {
		if landed.PullRequest == number {
			return landed.Head
		}
	}
	return ""
}

// NewState is an empty queue.
func NewState() *State {
	return &State{Version: StateVersion, NextBatchID: 1, Entries: map[PullRequestNumber]*Entry{}}
}

// BatchHolding is the batch holding the entry, or nil.
func (s *State) BatchHolding(entry PullRequestNumber) *Batch {
	for _, batch := range s.Batches {
		if batch.Holds(entry) {
			return batch
		}
	}
	return nil
}

// batchesByEntry is the batch holding each batched entry: BatchHolding for
// every entry at once, for the places that ask it of each entry in turn,
// where going through every batch for each made the cost grow with the
// square of the entries batched.
func (s *State) batchesByEntry() map[PullRequestNumber]*Batch {
	holding := map[PullRequestNumber]*Batch{}
	for _, batch := range s.Batches {
		for _, entry := range batch.Entries {
			// The first batch holding it, as BatchHolding answers.
			if holding[entry] == nil {
				holding[entry] = batch
			}
		}
	}
	return holding
}

// QueuedEntries is every entry's pull request number, ascending.
func (s *State) QueuedEntries() []PullRequestNumber {
	out := make([]PullRequestNumber, 0, len(s.Entries))
	for number := range s.Entries {
		out = append(out, number)
	}
	slices.Sort(out)
	return out
}

// RecordStatusComment remembers the status comment written for an entry
// still in the queue.
func (s *State) RecordStatusComment(entry PullRequestNumber, comment CommentID, digest string) {
	if queued := s.Entries[entry]; queued != nil {
		queued.StatusComment = &comment
		queued.StatusDigest = digest
	}
}

// Clone is a deep copy, so a plan can be compared with the state it started
// from.
func (s *State) Clone() *State {
	// Marshalled as it is, not as the state file: Encode's sorted, indented
	// layout is for the file's readers, and costs a second pass through
	// generic maps that reading it back does not need.
	data, err := json.Marshal(s)
	if err != nil {
		panic(err) // a State always encodes
	}
	// Unchecked: a copy is as sound as its original, and no more.
	clone, err := decodeState(data)
	if err != nil {
		panic(err)
	}
	return clone
}

// MarshalJSON writes empty collections as [] and {}, as v1 did.
func (s *State) MarshalJSON() ([]byte, error) {
	type plain State
	copied := plain(*s)
	if copied.Batches == nil {
		copied.Batches = []*Batch{}
	}
	if copied.Entries == nil {
		copied.Entries = map[PullRequestNumber]*Entry{}
	}
	data, err := json.Marshal(copied)
	if err != nil {
		return nil, fmt.Errorf("encoding the state: %w", err)
	}
	return data, nil
}

// Encode is the state file's text: indented, keys sorted and
// newline-terminated, laid out exactly as v1 wrote it, so switching between
// the two does not rewrite the whole file.
func (s *State) Encode() ([]byte, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encoding the state: %w", err)
	}
	// Through generic maps, so every key is written in sorted order whatever
	// the struct field order, with numbers kept exact.
	var sorted map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&sorted); err != nil {
		return nil, fmt.Errorf("sorting the state's keys: %w", err)
	}
	data, err = json.MarshalIndent(sorted, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encoding the state: %w", err)
	}
	return append(data, '\n'), nil
}

// ErrStateVersion is a state file in a format this version cannot read.
var ErrStateVersion = errors.New("unsupported merge queue state version")

// ErrStateConflict is a save of a State that another reconcile has replaced
// since this one read it: the save changed nothing, and the next reconcile
// starts from the state that won. Every store refuses such a save with it.
var ErrStateConflict = errors.New("the state changed under this reconcile")

// DecodeState reads a state file. Fields it does not know are ignored: the
// state outlives the code that wrote it. A state the queue could not have
// written is refused (ErrStateCorrupt).
func DecodeState(data []byte) (*State, error) {
	state, err := decodeState(data)
	if err != nil {
		return nil, err
	}
	if err := state.check(); err != nil {
		return nil, err
	}
	return state, nil
}

// decodeState reads a state file without checking what it holds.
func decodeState(data []byte) (*State, error) {
	var probe struct {
		Version json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("reading the merge queue state: %w", err)
	}
	if version, err := strconv.Atoi(string(probe.Version)); err != nil || version != StateVersion {
		return nil, fmt.Errorf("%w: %s", ErrStateVersion, probe.Version)
	}
	state := NewState()
	if err := json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("reading the merge queue state: %w", err)
	}
	if state.Entries == nil {
		state.Entries = map[PullRequestNumber]*Entry{}
	}
	for number, entry := range state.Entries {
		if entry == nil {
			delete(state.Entries, number)
		}
	}
	// A batch that holds no entry tests nothing, and the queue never writes
	// one: it is dropped like a null entry. The planner then abandons what
	// was built on it and deletes its branch as an orphan.
	state.Batches = slices.DeleteFunc(state.Batches, func(batch *Batch) bool {
		return batch == nil || len(batch.Entries) == 0
	})
	for _, batch := range state.Batches {
		// A state written before Reruns counted one rerun per check run it
		// lists, at least the attempts started.
		if batch.Reruns == 0 {
			batch.Reruns = len(batch.RerunChecks)
		}
	}
	return state, nil
}

// ErrStateCorrupt is a state file that reads as JSON but is not a state the
// queue could have written: one edited by hand, or damaged.
var ErrStateCorrupt = errors.New("the merge queue state is corrupt")

// check refuses a state whose entry is filed under another pull request's
// number: the queue finds an entry by the one and orders it by the other,
// so it cannot tell which pull request was meant. An error names what to
// repair in the state file.
func (s *State) check() error {
	for _, number := range s.QueuedEntries() {
		if entry := s.Entries[number]; entry.PullRequest != number {
			return fmt.Errorf("%w: the entry under %d says it is %s", ErrStateCorrupt, int(number), entry.PullRequest)
		}
	}
	return nil
}
