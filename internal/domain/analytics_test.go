package domain_test

import (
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
		{PullRequest: 4, Kind: domain.ExitEvicted, Reason: string(domain.EvictedConflict), At: "2026-01-01T01:00:00Z"},
		{PullRequest: 5, Kind: domain.ExitWithdrawn, Reason: string(domain.WithdrawnClosed), At: "2026-01-01T01:00:00Z"},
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
