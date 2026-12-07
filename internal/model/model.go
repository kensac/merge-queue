// Package model holds the queue's persisted state and what it observes from
// GitHub on each run.
//
// The state is one JSON document on the state branch. Its format is shared
// with the Python implementation (v1.x): every field that implementation
// wrote is read and written under the same name, and fields added since are
// optional, so a state written by either can be read by the other and a
// repository can switch with batches in flight.
package model

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
)

// StateVersion is the state format's version. Version 1 is the Python
// implementation's; later additions are optional fields, which version 1
// readers ignore.
const StateVersion = 1

// Entry is one queued pull request.
//
// Head is the commit the pull request pointed at when it was enqueued. A
// different head on a later run means someone pushed, and the entry leaves
// the queue: what was approved for merging is no longer what would merge.
//
// BatchLimit is set by bisection. An entry that was in a failed batch of n may
// only be retested in a batch of at most ceil(n / 2), so a failure narrows to
// one pull request in log2(n) rounds.
type Entry struct {
	BatchLimit   *int   `json:"batch_limit"`
	CommentID    *int64 `json:"comment_id"`
	EnqueuedAt   string `json:"enqueued_at"`
	Head         string `json:"head"`
	PR           int    `json:"pr"`
	Priority     int    `json:"priority"`
	StatusDigest string `json:"status_digest"`
}

// Batch is a set of pull requests tested together on one branch.
//
// Each batch branch has a pull request into the base. Branch protection
// counts required checks only from pull_request runs, so that pull request's
// CI is what judges the batch, and what lets the fast-forward through.
//
// Batches form a chain: the first is built on the base, each later one on the
// head of the one before it (a speculative batch). Landing the first moves
// the base to its head, which is exactly the base of the second.
type Batch struct {
	Base      string         `json:"base"`
	Branch    string         `json:"branch"`
	Commits   map[int]string `json:"commits"`
	CreatedAt string         `json:"created_at"`
	Head      string         `json:"head"`
	ID        int            `json:"id"`
	PRs       []int          `json:"prs"`
}

// Has reports whether the batch holds the pull request.
func (b *Batch) Has(pr int) bool { return slices.Contains(b.PRs, pr) }

// State is everything the queue remembers between runs.
type State struct {
	Version   int            `json:"version"`
	NextBatch int            `json:"next_batch"`
	Entries   map[int]*Entry `json:"entries"`
	Batches   []*Batch       `json:"batches"`
}

// NewState is an empty queue.
func NewState() *State {
	return &State{Version: StateVersion, NextBatch: 1, Entries: map[int]*Entry{}}
}

// BatchOf is the batch holding the pull request, or nil.
func (s *State) BatchOf(pr int) *Batch {
	for _, batch := range s.Batches {
		if batch.Has(pr) {
			return batch
		}
	}
	return nil
}

// Numbers is every queued pull request, in ascending order.
func (s *State) Numbers() []int {
	numbers := make([]int, 0, len(s.Entries))
	for number := range s.Entries {
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	return numbers
}

// MarshalJSON writes the batches list as [] rather than null when empty, as
// the Python implementation did.
func (s *State) MarshalJSON() ([]byte, error) {
	type plain State
	copied := plain(*s)
	if copied.Batches == nil {
		copied.Batches = []*Batch{}
	}
	if copied.Entries == nil {
		copied.Entries = map[int]*Entry{}
	}
	return json.Marshal(copied)
}

// Encode is the state file's text: indented, keys sorted, newline-terminated,
// laid out as the Python implementation wrote it, so a switch between the two
// does not rewrite the whole file.
func (s *State) Encode() ([]byte, error) {
	data, err := json.MarshalIndent(s.sorted(), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// sorted is the state as nested maps, so every key is written in sorted
// order whatever the struct field order.
func (s *State) sorted() map[string]any {
	var out map[string]any
	data, _ := json.Marshal(s)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	_ = decoder.Decode(&out)
	return out
}

// Decode reads a state file. Fields it does not know are ignored: the state
// outlives the code that wrote it.
func Decode(data []byte) (*State, error) {
	var probe struct {
		Version json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, fmt.Errorf("merge queue state is not JSON: %w", err)
	}
	if version, err := strconv.Atoi(string(probe.Version)); err != nil || version != StateVersion {
		return nil, fmt.Errorf("unsupported merge queue state version: %s", probe.Version)
	}
	state := NewState()
	if err := json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("merge queue state: %w", err)
	}
	if state.Entries == nil {
		state.Entries = map[int]*Entry{}
	}
	for number, entry := range state.Entries {
		if entry == nil {
			delete(state.Entries, number)
		}
	}
	return state, nil
}

// Verdict is what the required checks on a commit add up to.
type Verdict string

// The verdicts.
const (
	Success Verdict = "success"
	Pending Verdict = "pending"
	Failure Verdict = "failure"
)

// CheckReport is the required checks on one commit, reduced to a verdict.
//
// Failing and Pending name the required checks in each state, Cancelled
// those whose newest run was cancelled (counted as pending: a cancelled run
// judged nothing), and URLs links each check to its run, for the status
// comment.
type CheckReport struct {
	Verdict   Verdict
	Failing   []string
	Pending   []string
	Cancelled []string
	URLs      map[string]string
}

// Describe is the report as a phrase.
func (r CheckReport) Describe() string {
	switch r.Verdict {
	case Success:
		return "all required checks passed"
	case Failure:
		return "failed: " + join(r.Failing)
	default:
		return "waiting on: " + join(r.Pending)
	}
}

func join(items []string) string {
	out := ""
	for i, item := range items {
		if i > 0 {
			out += ", "
		}
		out += item
	}
	return out
}

// PullRequest is a pull request as observed this run.
type PullRequest struct {
	Number    int
	Head      string
	State     string // OPEN, CLOSED or MERGED
	Draft     bool
	Base      string
	Labels    map[string]bool
	Title     string
	Body      string
	Author    string
	HeadRef   string
	HeadRepo  string
	Checks    CheckReport
	URL       string
	NodeID    string
	AutoMerge bool
}

// HasAny reports whether the pull request carries any of the labels.
func (p *PullRequest) HasAny(labels ...string) bool {
	for _, label := range labels {
		if p.Labels[label] {
			return true
		}
	}
	return false
}

// Reason is why a pull request left the queue. Its text is the sentence shown.
type Reason string

// The reasons a pull request leaves the queue without landing.
const (
	Unlabelled     Reason = "the queue label was removed"
	Closed         Reason = "the pull request was closed"
	NewPush        Reason = "new commits were pushed after it was queued; label it again to requeue"
	ChecksFailed   Reason = "a required check failed on the pull request's own head"
	Draft          Reason = "it is a draft"
	WrongBase      Reason = "it does not target the queue's base branch"
	Admission      Reason = "its title or body failed an admission rule"
	Conflict       Reason = "it does not apply cleanly; rebase it onto main and label it again"
	WorkflowChange Reason = "it changes .github/workflows, which the workflow token cannot push; merge it directly"
	NoChanges      Reason = "it has no changes left against main"
	FailedAlone    Reason = "its batch failed and it failed again when tested on its own"
)
