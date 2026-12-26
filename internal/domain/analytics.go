package domain

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// Exit is how an entry left the queue (landed, or departed), kept in
// State.History.
type Exit struct {
	PullRequest PullRequestNumber `json:"pr"`
	// Kind is landed, evicted or withdrawn.
	Kind     string `json:"kind"`
	Reason   string `json:"reason,omitempty"`
	QueuedAt string `json:"queued_at"`
	At       string `json:"at"`
	// Batch and BatchSize are the batch it landed in, and TestedSince when
	// that batch was formed.
	Batch       BatchID `json:"batch,omitempty"`
	BatchSize   int     `json:"batch_size,omitempty"`
	TestedSince string  `json:"tested_since,omitempty"`
	// Title and Author are the pull request's, for the dashboard.
	Title  string `json:"title,omitempty"`
	Author string `json:"author,omitempty"`
}

// The kinds of Exit.
const (
	ExitLanded    = "landed"
	ExitEvicted   = "evicted"
	ExitWithdrawn = "withdrawn"
)

// MaxHistory bounds State.History.
const MaxHistory = 500

func (r *Reconciliation) remember(outcome Exit) {
	outcome.At = r.snapshot.Now
	if pullRequest := r.snapshot.PullRequests[outcome.PullRequest]; pullRequest != nil {
		outcome.Title, outcome.Author = pullRequest.Title, pullRequest.Author
	}
	r.state.History = append(r.state.History, outcome)
	if excess := len(r.state.History) - MaxHistory; excess > 0 {
		r.state.History = slices.Delete(r.state.History, 0, excess)
	}
}

// Analytics sums up the queue over a window of its history.
type Analytics struct {
	Window                     time.Duration
	Landed, Evicted, Withdrawn int
	// Landings counts the batches that landed.
	Landings int
	// Waits are from queued to landed.
	MedianWait, P90Wait time.Duration
	MeanBatchSize       float64
	// Evictions counts evictions by reason, Flakes flakes by check.
	Evictions map[string]int
	Flakes    map[CheckName]FlakeCount
	// Queued and Testing are the queue now.
	Queued, Testing int
}

// FlakeCount is how often a check flaked in the window, and on which batch
// it flaked last.
type FlakeCount struct {
	Count int
	Last  BatchID
}

// Analyze sums up the state's history in the window before now.
func Analyze(state *State, now time.Time, window time.Duration) Analytics {
	a := Analytics{Window: window, Evictions: map[string]int{}, Flakes: map[CheckName]FlakeCount{},
		Queued: len(state.Entries), Testing: len(state.Batches)}
	within := func(at string) bool {
		when, err := time.Parse(time.RFC3339, at)
		return err == nil && !when.Before(now.Add(-window)) && !when.After(now)
	}
	var waits []time.Duration
	batches := map[BatchID]int{}
	for _, outcome := range state.History {
		if !within(outcome.At) {
			continue
		}
		switch outcome.Kind {
		case ExitLanded:
			a.Landed++
			batches[outcome.Batch] = outcome.BatchSize
			queued, errQueued := time.Parse(time.RFC3339, outcome.QueuedAt)
			landed, errLanded := time.Parse(time.RFC3339, outcome.At)
			if errQueued == nil && errLanded == nil {
				waits = append(waits, landed.Sub(queued))
			}
		case ExitEvicted:
			a.Evicted++
			a.Evictions[outcome.Reason]++
		case ExitWithdrawn:
			a.Withdrawn++
		}
	}
	a.Landings = len(batches)
	if a.Landings > 0 {
		total := 0
		for _, size := range batches {
			total += size
		}
		a.MeanBatchSize = float64(total) / float64(a.Landings)
	}
	if len(waits) > 0 {
		slices.Sort(waits)
		a.MedianWait = waits[len(waits)/2]
		a.P90Wait = waits[min(len(waits)-1, len(waits)*9/10)]
	}
	for _, flake := range state.Flakes {
		if within(flake.At) {
			a.Flakes[flake.Check] = FlakeCount{Count: a.Flakes[flake.Check].Count + 1, Last: flake.Batch}
		}
	}
	return a
}

// Markdown renders the analytics for a job summary: the summary table and
// its breakdowns, evictions by reason and flakes by check.
func (a Analytics) Markdown() string {
	return fmt.Sprintf("### The last %s\n\n", humanDuration(a.Window)) + a.Summary() + a.EvictionReasons() + a.FlakyChecks()
}

// Summary is the analytics' summary table.
func (a Analytics) Summary() string {
	var b strings.Builder
	b.WriteString("| Queued now | Batches testing | Landed | Evicted | Withdrawn | Landings | Mean batch | Median wait | 90th percentile wait |\n")
	b.WriteString("| --: | --: | --: | --: | --: | --: | --: | --: | --: |\n")
	fmt.Fprintf(&b, "| %d | %d | %d | %d | %d | %d | %.1f | %s | %s |\n", a.Queued, a.Testing, a.Landed, a.Evicted,
		a.Withdrawn, a.Landings, a.MeanBatchSize, humanDuration(a.MedianWait), humanDuration(a.P90Wait))
	return b.String()
}

// EvictionReasons is a table of the evictions by reason, "" with none.
func (a Analytics) EvictionReasons() string {
	if len(a.Evictions) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n| Evicted because | Pull requests |\n| --- | --: |\n")
	for _, reason := range sortedKeys(a.Evictions) {
		fmt.Fprintf(&b, "| %s | %d |\n", reason, a.Evictions[reason])
	}
	return b.String()
}

// FlakyChecks is a table of the flakes by check, "" with none.
func (a Analytics) FlakyChecks() string {
	if len(a.Flakes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n| Flaky check | Flakes |\n| --- | --: |\n")
	for _, check := range sortedKeys(a.Flakes) {
		fmt.Fprintf(&b, "| %s | %d |\n", check, a.Flakes[check].Count)
	}
	return b.String()
}

func sortedKeys[K ~string, V any](m map[K]V) []K {
	keys := make([]K, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// humanDuration is a duration to the minute, or "-" for none.
func humanDuration(d time.Duration) string {
	switch {
	case d <= 0:
		return "-"
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	case d >= 24*time.Hour:
		return "1 day"
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%dm", max(1, int(d/time.Minute)))
}
