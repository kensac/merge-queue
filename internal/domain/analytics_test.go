package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

func history() *domain.State {
	state := domain.NewState()
	state.History = []domain.Exit{
		{PullRequest: 1, Kind: domain.ExitLanded, QueuedAt: "2026-01-01T00:00:00Z", At: "2026-01-01T00:20:00Z", Batch: 1, BatchSize: 2},
		{PullRequest: 2, Kind: domain.ExitLanded, QueuedAt: "2026-01-01T00:05:00Z", At: "2026-01-01T00:20:00Z", Batch: 1, BatchSize: 2},
		{PullRequest: 3, Kind: domain.ExitLanded, QueuedAt: "2026-01-01T00:00:00Z", At: "2026-01-01T02:00:00Z", Batch: 2, BatchSize: 1},
		{PullRequest: 4, Kind: domain.ExitEvicted, Reason: domain.EvictedConflict.Text(), At: "2026-01-01T01:00:00Z"},
		{PullRequest: 5, Kind: domain.ExitWithdrawn, Reason: domain.WithdrawnClosed.Text(), At: "2026-01-01T01:00:00Z"},
		// Outside the window.
		{PullRequest: 6, Kind: domain.ExitLanded, QueuedAt: "2025-12-01T00:00:00Z", At: "2025-12-01T00:20:00Z", Batch: 9, BatchSize: 1},
	}
	state.Flakes = []domain.Flake{{Check: "e2e", Batch: 2, At: "2026-01-01T02:00:00Z"}}
	state.Entries[7] = &domain.Entry{PullRequest: 7, QueuedAt: "2026-01-01T02:30:00Z"}
	return state
}

func TestAnalyticsSumUpTheWindow(t *testing.T) {
	t.Parallel()
	a := domain.Analyze(history(), time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC), domain.AnalyticsWindow)
	if a.Landed != 3 || a.Evicted != 1 || a.Withdrawn != 1 || a.Landings != 2 || a.MeanBatchSize != 1.5 ||
		a.MedianWait != 20*time.Minute || a.P90Wait != 2*time.Hour || a.Flakes["e2e"] != (domain.FlakeCount{Count: 1, Last: 2}) || a.Queued != 1 {
		t.Fatalf("analytics = %+v", a)
	}
	golden(t, "analytics", a.Markdown())
}

// The window takes an exit that left exactly a window ago and one leaving
// now; it leaves out one a second older, one stamped after now, and one
// whose time does not parse. A flake's last batch is its newest in the
// window.
func TestAnalyticsCountWhatLeftWithinTheWindowEdgesIncluded(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
	stamp := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339) }
	evicted := func(n int, at string) domain.Exit {
		return domain.Exit{PullRequest: domain.PullRequestNumber(n), Kind: domain.ExitEvicted,
			Reason: domain.EvictedConflict.Text(), At: at}
	}
	state := domain.NewState()
	state.History = []domain.Exit{
		evicted(1, stamp(domain.AnalyticsWindow+time.Second)),
		evicted(2, stamp(domain.AnalyticsWindow)),
		evicted(3, stamp(0)),
		evicted(4, stamp(-time.Second)),
		evicted(5, "yesterday"),
	}
	state.Flakes = []domain.Flake{
		{Check: "e2e", Batch: 2, At: stamp(domain.AnalyticsWindow + time.Second)},
		{Check: "e2e", Batch: 3, At: stamp(domain.AnalyticsWindow)},
		{Check: "e2e", Batch: 5, At: stamp(time.Hour)},
		{Check: "lint", Batch: 5, At: stamp(time.Hour)},
		{Check: "e2e", Batch: 8, At: stamp(-time.Second)},
	}
	a := domain.Analyze(state, now, domain.AnalyticsWindow)
	if a.Evicted != 2 || a.Evictions[domain.EvictedConflict.Text()] != 2 {
		t.Errorf("%d evictions in the window, want those of #2 and #3: %+v", a.Evicted, a)
	}
	if want := (domain.FlakeCount{Count: 2, Last: 5}); a.Flakes["e2e"] != want || a.Flakes["lint"].Count != 1 {
		t.Errorf("flakes = %+v", a.Flakes)
	}
	if a.MedianWait != 0 || a.P90Wait != 0 || a.MeanBatchSize != 0 {
		t.Errorf("waits and batch sizes with no landing: %+v", a)
	}
}

// exitsBefore is count landings, a minute apart, the newest ago before the
// fixture's reconcile.
func exitsBefore(f *fixture, count int, ago time.Duration) []domain.Exit {
	now, err := time.Parse(time.RFC3339, f.snapshot.Now)
	if err != nil {
		f.t.Fatal(err)
	}
	exits := make([]domain.Exit, count)
	for i := range exits {
		left := now.Add(-ago - time.Duration(count-1-i)*time.Minute)
		exits[i] = domain.Exit{PullRequest: domain.PullRequestNumber(1000 + i), Kind: domain.ExitLanded,
			QueuedAt: left.Add(-time.Hour).Format(time.RFC3339), At: left.Format(time.RFC3339), Batch: domain.BatchID(i + 1), BatchSize: 1}
	}
	return exits
}

// The history keeps every exit the analytics and the charts still count,
// however many there were: a busy week is summed whole. Past the window it
// keeps only the most recent, and it never outgrows the state file.
func TestTheHistoryKeepsTheWindowWholeAndTheMostRecentPastIt(t *testing.T) {
	t.Parallel()
	const recent = 500 // minHistory
	cases := map[string]struct {
		exits int
		ago   time.Duration
		kept  int
	}{
		"a busy week is kept whole":                        {exits: recent + 100, ago: time.Hour, kept: recent + 100 + 1},
		"exits past the window leave past the most recent": {exits: recent + 100, ago: 30 * 24 * time.Hour, kept: recent},
		"the history never outgrows its bound":             {exits: domain.MaxHistory + 100, ago: time.Hour, kept: domain.MaxHistory},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.state.History = exitsBefore(f, tc.exits, tc.ago)
			// Unlabelled while queued: withdrawn, which is one more exit.
			f.pullRequest(1, func(pullRequest *domain.PullRequest) { pullRequest.Labels = nil })
			f.queued(1)
			plan, _ := f.plan()
			history := plan.State.History
			if len(history) != tc.kept {
				t.Fatalf("the history keeps %d exits, want %d", len(history), tc.kept)
			}
			if newest := history[len(history)-1]; newest.PullRequest != 1 || newest.Kind != domain.ExitWithdrawn {
				t.Fatalf("the newest exit is %+v", newest)
			}
			if oldest, want := history[0].PullRequest, domain.PullRequestNumber(1000+tc.exits+1-tc.kept); oldest != want {
				t.Fatalf("the oldest exit kept is %s, want %s", oldest, want)
			}
		})
	}
}

// The state is read through GitHub's contents API, which leaves out the
// content of a file over 1 MB: a history and flakes at their bounds, every
// title as long as GitHub allows, stay under it.
func TestAStateWithItsRecordsFullIsSmallEnoughToReadBack(t *testing.T) {
	t.Parallel()
	const inlineLimit, longestTitle = 1_000_000, 256
	const when = "2026-01-01T00:00:00+00:00"
	state := domain.NewState()
	for i := range domain.MaxHistory {
		state.History = append(state.History, domain.Exit{PullRequest: domain.PullRequestNumber(10000 + i), Kind: domain.ExitLanded,
			QueuedAt: when, TestedSince: when, At: when, Batch: 10000, BatchSize: 10,
			Title: strings.Repeat("t", longestTitle), Author: "an-author-with-a-long-login"})
	}
	for range domain.MaxFlakes {
		state.Flakes = append(state.Flakes, domain.Flake{Check: "build / linux (amd64)", Batch: 10000,
			Entries: make([]domain.PullRequestNumber, 10), At: when})
	}
	data, err := state.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(data) >= inlineLimit {
		t.Fatalf("the state takes %d bytes, and GitHub serves fewer than %d", len(data), inlineLimit)
	}
}

// A week with more exits than the history keeps regardless of age is still
// counted whole by the analytics.
func TestAnalyticsCountABusyWeekWhole(t *testing.T) {
	t.Parallel()
	const landed = 600
	f := newFixture(t)
	f.state.History = exitsBefore(f, landed, time.Hour)
	f.pullRequest(1, func(pullRequest *domain.PullRequest) { pullRequest.Labels = nil })
	f.queued(1)
	plan, _ := f.plan()
	now, _ := time.Parse(time.RFC3339, f.snapshot.Now)
	if a := domain.Analyze(plan.State, now, domain.AnalyticsWindow); a.Landed != landed || a.Withdrawn != 1 {
		t.Fatalf("analytics count %d landed and %d withdrawn of %d and 1", a.Landed, a.Withdrawn, landed)
	}
}

// The flakes of the week the analytics sum up are kept past the most recent
// too, up to their bound.
func TestTheFlakesKeepTheWeekWholeAndTheMostRecentPastIt(t *testing.T) {
	t.Parallel()
	const recent = 200 // minFlakes
	cases := map[string]struct {
		flakes int
		at     string
		kept   int
	}{
		"a flaky week is kept whole":                      {flakes: recent + 50, at: "2026-01-01T00:00:00Z", kept: recent + 50 + 1},
		"flakes past the week leave past the most recent": {flakes: recent + 50, at: "2025-12-01T00:00:00Z", kept: recent},
		"the flakes never outgrow their bound":            {flakes: domain.MaxFlakes + 50, at: "2026-01-01T00:00:00Z", kept: domain.MaxFlakes},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			for i := range tc.flakes {
				f.state.Flakes = append(f.state.Flakes, domain.Flake{Check: "check", Batch: domain.BatchID(1000 + i), At: tc.at})
			}
			f.queued(1)
			f.batch(&passed, 1).FlakyCandidates = []domain.CheckName{"check"}
			plan, _ := f.plan()
			if len(plan.State.Flakes) != tc.kept {
				t.Fatalf("the state keeps %d flakes, want %d", len(plan.State.Flakes), tc.kept)
			}
		})
	}
}
