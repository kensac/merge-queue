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

// wait is how long the entry was in the queue, from queued to leaving it;
// false when either time is missing.
func (e Exit) wait() (time.Duration, bool) { return between(e.QueuedAt, e.At) }

// tested is how long the batch it landed in took, from formed to landed;
// false when either time is missing.
func (e Exit) tested() (time.Duration, bool) { return between(e.TestedSince, e.At) }

// between is how long passed from one of the state's times to another;
// false when either does not parse.
func between(from, to string) (time.Duration, bool) {
	start, errStart := time.Parse(time.RFC3339, from)
	end, errEnd := time.Parse(time.RFC3339, to)
	if errStart != nil || errEnd != nil {
		return 0, false
	}
	return end.Sub(start), true
}

// The kinds of Exit.
const (
	ExitLanded    = "landed"
	ExitEvicted   = "evicted"
	ExitWithdrawn = "withdrawn"
)

// minHistory is how many exits State.History keeps however old they are. The
// dashboard takes a batch's ETA from the most recent landings and offers to
// requeue by a pull request's newest exit, neither within a window, so a
// queue that was quiet for weeks still has both.
const minHistory = 500

// MaxHistory bounds State.History. The state is one file read through
// GitHub's contents API, which serves a file inline only up to 1 MB: past
// that the queue could not read its own state. An exit takes about 350 bytes
// of the indented file, and about 550 with a title of the 256 characters
// GitHub allows (more when they are not ASCII), so this many leave room for
// the rest of the state. It cuts the retention window short only past about
// seventy exits a day.
const MaxHistory = 2 * minHistory

// day is a calendar day's length, as the dashboard counts days (in UTC).
const day = 24 * time.Hour

// historyWindow is how far back the readers of State.History sum it: the
// analytics over AnalyticsWindow, the dashboard's charts over ChartDays. An
// exit younger than this is kept past minHistory, so a busy week is counted
// whole.
const historyWindow = max(AnalyticsWindow, ChartDays*day)

func (r *Reconciliation) remember(outcome Exit) {
	outcome.At = r.snapshot.Now
	if pullRequest := r.snapshot.PullRequests[outcome.PullRequest]; pullRequest != nil {
		outcome.Title, outcome.Author = pullRequest.Title, pullRequest.Author
	}
	r.state.History = trimOldest(append(r.state.History, outcome), func(exit Exit) string { return exit.At },
		r.snapshot.Now, retention{floor: minHistory, limit: MaxHistory, window: historyWindow})
}

// retention is how much of a record the state keeps: the newest floor
// whatever their age, those made within the window before now past that, and
// never more than limit.
type retention struct {
	floor, limit int
	window       time.Duration
}

// trimOldest drops from records, which are in the order they were made, the
// oldest that keep does not hold. at is when a record was made; one whose
// time does not parse counts as older than the window.
func trimOldest[T any](records []T, at func(T) string, now string, keep retention) []T {
	beyondFloor := len(records) - keep.floor
	if beyondFloor <= 0 {
		return records
	}
	drop := max(0, len(records)-keep.limit)
	current, err := time.Parse(time.RFC3339, now)
	if err != nil {
		return slices.Delete(records, 0, beyondFloor)
	}
	for ; drop < beyondFloor; drop++ {
		made, err := time.Parse(time.RFC3339, at(records[drop]))
		if err == nil && current.Sub(made) <= keep.window {
			break
		}
	}
	return slices.Delete(records, 0, drop)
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
			if wait, ok := outcome.wait(); ok {
				waits = append(waits, wait)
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
	slices.Sort(waits)
	a.MedianWait, a.P90Wait = percentile(waits, medianPercent), percentile(waits, p90Percent)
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
		fmt.Fprintf(&b, "| %s | %d |\n", escapeCell(string(check)), a.Flakes[check].Count)
	}
	return b.String()
}

// The percentiles the analytics report.
const (
	medianPercent = 50
	p90Percent    = 90
)

// percentile is the duration percent of the way through sorted ones, 0 for
// none: the one at index n*percent/100, or the last. For the median that is
// the upper of an even count's middle two. It is not the nearest rank, which
// sits one lower whenever n*percent is a multiple of 100; the figures the
// queue has always reported are these.
func percentile(sorted []time.Duration, percent int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[min(len(sorted)-1, len(sorted)*percent/100)]
}

// median is the median of durations in any order, 0 for none.
func median(durations []time.Duration) time.Duration {
	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	return percentile(sorted, medianPercent)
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
	case d >= 2*day:
		return fmt.Sprintf("%d days", int(d/day))
	case d >= day:
		return "1 day"
	case d >= time.Hour:
		return fmt.Sprintf("%dh %dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
	}
	return fmt.Sprintf("%dm", max(1, int(d/time.Minute)))
}
