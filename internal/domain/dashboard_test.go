package domain_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

var dashboardNow = time.Date(2026, 1, 14, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) string { return dashboardNow.Add(-d).Format(time.RFC3339) }

// dashboardWorld is a repository's queue for rendering the dashboard.
type dashboardWorld struct {
	settings domain.Settings
	state    *domain.State
	snapshot *domain.Snapshot
}

func newDashboardWorld() *dashboardWorld {
	return &dashboardWorld{
		settings: domain.Settings{Base: "main", QueueLabel: "ready-to-merge", HotfixLabel: "ready-to-merge:hotfix",
			Dashboard: true, DashboardLabel: "merge-queue:dashboard"},
		state: domain.NewState(),
		snapshot: &domain.Snapshot{
			Repository: "o/r", PullRequests: map[domain.PullRequestNumber]*domain.PullRequest{},
			BatchVerdicts:     map[domain.BatchID]domain.Verdict{},
			BatchPullRequests: map[domain.BranchName]domain.PullRequestNumber{},
			Requirements:      []domain.CheckRequirement{{Name: "build"}, {Name: "lint"}, {Name: "test"}},
		},
	}
}

func (w *dashboardWorld) queue(n int, queued time.Duration, change ...func(*domain.PullRequest, *domain.Entry)) {
	number := domain.PullRequestNumber(n)
	pullRequest := &domain.PullRequest{Number: number, State: domain.PullRequestOpen, BaseBranch: "main",
		HeadBranch: domain.BranchName(fmt.Sprintf("feature-%d", n)), HeadRepository: "o/r",
		Title: fmt.Sprintf("Change %d", n), Author: "alice", OwnVerdict: domain.Verdict{Outcome: domain.Passed}}
	entry := &domain.Entry{PullRequest: number, QueuedAt: at(queued)}
	for _, apply := range change {
		apply(pullRequest, entry)
	}
	w.snapshot.PullRequests[number] = pullRequest
	w.state.Entries[number] = entry
}

func (w *dashboardWorld) batch(id int, formed time.Duration, verdict *domain.Verdict, numbers ...int) {
	batch := &domain.Batch{ID: domain.BatchID(id), Branch: domain.BranchName(fmt.Sprintf("merge-queue/batch-%d", id)),
		CreatedAt: at(formed)}
	for _, n := range numbers {
		batch.Entries = append(batch.Entries, domain.PullRequestNumber(n))
	}
	w.state.Batches = append(w.state.Batches, batch)
	w.snapshot.BatchPullRequests[batch.Branch] = domain.PullRequestNumber(100 + id)
	if verdict != nil {
		w.snapshot.BatchVerdicts[batch.ID] = *verdict
	}
}

func (w *dashboardWorld) render(t *testing.T, name string) string {
	t.Helper()
	body := domain.Dashboard(w.settings, w.state, w.snapshot, domain.PriorityThenFIFO{}, dashboardNow)
	golden(t, "dashboard-"+name, body)
	return body
}

func checks(states ...domain.CheckState) domain.Verdict {
	verdict := domain.Verdict{Outcome: domain.Pending, Newest: map[domain.CheckName]domain.Check{}}
	for i, name := range []domain.CheckName{"build", "lint", "test"} {
		if i < len(states) {
			verdict.Newest[name] = domain.Check{Name: name, State: states[i],
				Link: fmt.Sprintf("https://github.com/o/r/actions/runs/%d/job/%d", 7, i)}
		}
	}
	return verdict
}

// history gives the state a week of landings, an eviction and a flake.
func (w *dashboardWorld) history() {
	for day := range 6 {
		for n := range day % 3 {
			landed := time.Duration(day)*24*time.Hour + time.Duration(n)*time.Hour
			w.state.History = append(w.state.History, domain.Exit{
				PullRequest: domain.PullRequestNumber(40 + day*3 + n), Kind: domain.ExitLanded,
				QueuedAt: at(landed + time.Duration(20+10*n)*time.Minute), TestedSince: at(landed + 15*time.Minute),
				At: at(landed), Batch: domain.BatchID(30 + day), BatchSize: day % 3, Title: "Landed change", Author: "bob",
			})
		}
	}
	w.state.History = append(w.state.History, domain.Exit{PullRequest: 9, Kind: domain.ExitEvicted,
		Reason: string(domain.EvictedConflict), QueuedAt: at(5 * time.Hour), At: at(4 * time.Hour), Title: "Rename | things", Author: "carol"})
	w.state.Flakes = []domain.Flake{{Check: "test", Batch: 33, At: at(30 * time.Hour)}}
	slices.SortStableFunc(w.state.History, func(a, b domain.Exit) int { return strings.Compare(a.At, b.At) })
}

func TestTheDashboardOfAnEmptyQueue(t *testing.T) {
	t.Parallel()
	body := newDashboardWorld().render(t, "empty")
	if !strings.Contains(body, "No batch is testing.") || strings.Contains(body, "Act on a queued") {
		t.Fatalf("dashboard:\n%s", body)
	}
}

func TestTheDashboardOfAFrozenQueue(t *testing.T) {
	t.Parallel()
	w := newDashboardWorld()
	w.snapshot.Freezes = []domain.Freeze{{Issue: 58, Title: "Release"}}
	w.queue(1, 40*time.Minute)
	body := w.render(t, "frozen")
	if !strings.Contains(body, "Unfreeze the queue (frozen by #58) <!-- mq:action=unfreeze -->") ||
		strings.Contains(body, "mq:action=freeze ") || !strings.Contains(body, "queue-frozen") {
		t.Fatalf("dashboard:\n%s", body)
	}
}

func TestTheDashboardOfBatchesWithAFailure(t *testing.T) {
	t.Parallel()
	w := newDashboardWorld()
	w.history()
	w.queue(1, 50*time.Minute)
	w.queue(2, 45*time.Minute)
	w.queue(3, 30*time.Minute)
	w.queue(4, 5*time.Minute, func(pullRequest *domain.PullRequest, _ *domain.Entry) {
		pullRequest.OwnVerdict = domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"test"}}
	})
	w.queue(5, 2*time.Minute, func(_ *domain.PullRequest, entry *domain.Entry) { entry.Priority = domain.UrgentPriority })
	failing := checks(domain.CheckPassed, domain.CheckFailed, domain.CheckRunning)
	w.batch(7, 12*time.Minute, &failing, 1, 2)
	w.batch(8, 3*time.Minute, nil, 3)
	body := w.render(t, "batches")
	for _, want := range []string{"**1/3**", "❌ lint", "[**7**](https://github.com/o/r/pull/107)", "12m",
		"Requeue [#9](https://github.com/o/r/pull/9) Rename \\| things", "- [ ] Make #4 (Change 4) a hotfix", "🔥 hotfix",
		"xychart-beta", "<summary><b>Flaky checks this week</b> (1)</summary>", "own checks waiting on: test"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Make #5 (Change 5) a hotfix") {
		t.Errorf("a hotfix is offered to become one")
	}
}

func TestTheDashboardOfLanesAndStacks(t *testing.T) {
	t.Parallel()
	w := newDashboardWorld()
	w.settings.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
	w.settings.PriorityLevels = map[string]int{"high": 5}
	w.queue(1, time.Hour, func(pullRequest *domain.PullRequest, _ *domain.Entry) {
		pullRequest.ChangedFiles = []string{"web/a.ts"}
	})
	w.queue(2, 50*time.Minute, func(pullRequest *domain.PullRequest, entry *domain.Entry) {
		pullRequest.ChangedFiles = []string{"api/b.go"}
		entry.Priority = 5
	})
	w.queue(3, 10*time.Minute, func(pullRequest *domain.PullRequest, _ *domain.Entry) {
		pullRequest.ChangedFiles = []string{"api/c.go"}
		pullRequest.BaseBranch = "feature-2"
	})
	passing := checks(domain.CheckPassed, domain.CheckPassed)
	w.batch(4, 6*time.Minute, &passing, 1)
	body := w.render(t, "lanes-and-stacks")
	for _, want := range []string{"| Lane |", "| api | high |", "| Stacked on |", "| [#2](https://github.com/o/r/pull/2) |",
		"<sub>lane web</sub>", "**2/3**"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestTickedBoxesAreReadOnceEachAndUnknownOnesSetApart(t *testing.T) {
	t.Parallel()
	body := strings.Join([]string{
		"- [x] Reconcile now <!-- mq:action=reconcile -->",
		"- [ ] Freeze the queue <!-- mq:action=freeze -->",
		"- [X] Requeue #9 <!-- mq:action=requeue pr=9 -->",
		"  - [x] Remove #3 from the queue <!-- mq:action=dequeue pr=3 -->",
		"- [x] Remove #3 again <!-- mq:action=dequeue pr=3 -->",
		"- [x] Launch <!-- mq:action=launch -->",
		"- [x] Requeue nobody <!-- mq:action=requeue -->",
		"- [x] Reconcile #4 <!-- mq:action=reconcile pr=4 -->",
		"- [x] A box of someone's own",
		"| - [x] in a table <!-- mq:action=freeze --> |",
	}, "\n")
	ticked, unknown := domain.TickedBoxes(body)
	want := []domain.Box{{Action: "reconcile"}, {Action: "requeue", PullRequest: 9}, {Action: "dequeue", PullRequest: 3}}
	if !slices.Equal(ticked, want) {
		t.Errorf("ticked = %v", ticked)
	}
	if len(unknown) != 3 || !strings.Contains(unknown[0], "launch") {
		t.Errorf("unknown = %q", unknown)
	}
	unticked := domain.UntickBoxes(body)
	if again, unknownAgain := domain.TickedBoxes(unticked); len(again) != 0 || len(unknownAgain) != 0 {
		t.Errorf("unticked still has %v %v:\n%s", again, unknownAgain, unticked)
	}
	if !strings.Contains(unticked, "- [x] A box of someone's own") || !strings.Contains(unticked, "  - [ ] Remove #3") {
		t.Errorf("unticking changed more than the queue's boxes:\n%s", unticked)
	}
}

func TestEveryBoxTheDashboardOffersIsOneItReads(t *testing.T) {
	t.Parallel()
	w := newDashboardWorld()
	w.history()
	w.queue(1, time.Hour)
	body := domain.Dashboard(w.settings, w.state, w.snapshot, domain.PriorityThenFIFO{}, dashboardNow)
	ticked, unknown := domain.TickedBoxes(strings.ReplaceAll(body, "- [ ]", "- [x]"))
	if len(unknown) != 0 || len(ticked) != 5 {
		t.Fatalf("ticked %v, unknown %v", ticked, unknown)
	}
}
