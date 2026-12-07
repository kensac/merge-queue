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
		a.MedianWait != 20*time.Minute || a.P90Wait != 2*time.Hour || a.Flakes["e2e"] != 1 || a.Queued != 1 {
		t.Fatalf("analytics = %+v", a)
	}
	golden(t, "analytics", a.Markdown())
}

func TestTheDashboardShowsTheQueueAndItsAnalytics(t *testing.T) {
	t.Parallel()
	state := history()
	state.Entries[8] = &domain.Entry{PullRequest: 8, QueuedAt: "2026-01-01T02:00:00Z"}
	state.Batches = []*domain.Batch{{ID: 3, Entries: []domain.PullRequestNumber{8}, Branch: "merge-queue/batch-3",
		Why: "the only ready entry"}}
	snapshot := &domain.Snapshot{
		PullRequests: map[domain.PullRequestNumber]*domain.PullRequest{7: {Number: 7, Title: "Add a thing"}},
		BatchVerdicts: map[domain.BatchID]domain.Verdict{3: {
			Outcome: domain.Pending, Pending: []domain.CheckName{"ci"},
			Links: map[domain.CheckName]string{"ci": "https://github.com/o/r/actions/runs/1"},
		}},
		Freezes: []domain.Freeze{{Issue: 40, Title: "Release"}},
	}
	golden(t, "dashboard", domain.Dashboard(state, snapshot, domain.PriorityThenFIFO{},
		time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)))
}
