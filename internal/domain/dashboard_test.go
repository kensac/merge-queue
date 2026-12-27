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
	w.mentionsNoOne(t, body)
	golden(t, "dashboard-"+name, body)
	return body
}

// mentionsNoOne fails the test if the body mentions an author: GitHub
// notifies whoever an issue's body mentions, each time one is added.
func (w *dashboardWorld) mentionsNoOne(t *testing.T, body string) {
	t.Helper()
	authors := map[string]bool{}
	for _, pullRequest := range w.snapshot.PullRequests {
		authors[pullRequest.Author] = true
	}
	for _, exit := range w.state.History {
		authors[exit.Author] = true
	}
	for author := range authors {
		if author != "" && strings.Contains(body, "@"+author) {
			t.Errorf("the dashboard mentions @%s:\n%s", author, body)
		}
	}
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
		Reason: domain.EvictedConflict.Text(), QueuedAt: at(5 * time.Hour), At: at(4 * time.Hour), Title: "Rename | things", Author: "carol"})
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
	if flakes := strings.Count(body, "| test | 1 "); flakes != 1 {
		t.Errorf("the flaky check is listed %d times", flakes)
	}
	_, charts, _ := strings.Cut(body, "<summary><b>The last 14 days</b></summary>")
	charts, _, _ = strings.Cut(charts, "</details>")
	if strings.Contains(charts, "7 days") {
		t.Errorf("the 14 days' charts hold the last 7 days' analytics:\n%s", charts)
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

// The charts count a landing on the UTC day it landed, over the last
// ChartDays days, today included. A day with no landing plots 0 for its
// wait: mermaid cannot leave a point out.
func TestTheChartsCountALandingOnItsUTCDayOverTheirDays(t *testing.T) {
	t.Parallel()
	landedAt := func(when string, waited time.Duration) domain.Exit {
		left, err := time.Parse(time.RFC3339, when)
		if err != nil {
			t.Fatal(err)
		}
		return domain.Exit{PullRequest: 5, Kind: domain.ExitLanded, QueuedAt: left.Add(-waited).Format(time.RFC3339),
			At: when, Batch: 2, BatchSize: 1}
	}
	w := newDashboardWorld()
	// dashboardNow is noon on 01-14, so the charts start on 01-01.
	w.state.History = []domain.Exit{
		landedAt("2025-12-31T23:59:59Z", 50*time.Minute),      // The day before the first: left out.
		landedAt("2026-01-01T00:00:00Z", 40*time.Minute),      // The first day's first second.
		landedAt("2026-01-13T23:59:59Z", 10*time.Minute),      // Yesterday's last second,
		landedAt("2026-01-14T01:30:00+02:00", 30*time.Minute), // and yesterday still, in UTC.
		landedAt("2026-01-14T00:00:00Z", 20*time.Minute),      // Today's first second.
		{PullRequest: 6, Kind: domain.ExitEvicted, QueuedAt: "2026-01-14T00:00:00Z", At: "2026-01-14T01:00:00Z"},
	}
	body := domain.Dashboard(w.settings, w.state, w.snapshot, domain.PriorityThenFIFO{}, dashboardNow)
	for _, want := range []string{
		`    x-axis ["01-01", "01-02", "01-03", "01-04", "01-05", "01-06", "01-07", "01-08", "01-09", "01-10", "01-11", "01-12", "01-13", "01-14"]`,
		`    y-axis "Landed" 0 --> 2`,
		"    bar [1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 1]",
		`    y-axis "Minutes" 0 --> 40`,
		// Of yesterday's two waits the median is the upper one.
		"    line [40, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 30, 20]",
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	w.state.History = w.state.History[:1]
	if body := domain.Dashboard(w.settings, w.state, w.snapshot, domain.PriorityThenFIFO{}, dashboardNow); strings.Contains(body, "xychart") {
		t.Errorf("charts with no landing in their days:\n%s", body)
	}
}

// A check is named by whoever wrote its workflow, and a matrix job's name
// often holds punctuation: none of it may break the table it is listed in.
func TestACheckNameDoesNotBreakTheTablesItIsListedIn(t *testing.T) {
	t.Parallel()
	const name = "build | linux [amd64] <fast>"
	// In a link's label the brackets are escaped too.
	const inCell, inLabel = `build \| linux [amd64] &lt;fast&gt;`, `build \| linux \[amd64\] &lt;fast&gt;`
	w := newDashboardWorld()
	w.snapshot.Requirements = []domain.CheckRequirement{{Name: name}}
	w.queue(1, 20*time.Minute)
	w.batch(7, 12*time.Minute, &domain.Verdict{Outcome: domain.Pending, Newest: map[domain.CheckName]domain.Check{
		name: {Name: name, State: domain.CheckRunning, Link: "https://github.com/o/r/actions/runs/7/job/1"},
	}}, 1)
	w.state.Flakes = []domain.Flake{{Check: name, Batch: 3, At: at(time.Hour)}}
	body := domain.Dashboard(w.settings, w.state, w.snapshot, domain.PriorityThenFIFO{}, dashboardNow)
	summary := domain.Analyze(w.state, dashboardNow, domain.AnalyticsWindow).Markdown()
	// cells is how many cells a table row has: its unescaped bars, less one.
	cells := func(row string) int {
		return strings.Count(row, "|") - strings.Count(row, `\|`) - 1
	}
	rows := map[string]struct {
		text, holding string
		cells         int
	}{
		"the batch on the dashboard":   {text: body, holding: "[⏳ " + inLabel + "](https://github.com/o/r/actions/runs/7/job/1)", cells: 5},
		"the flake on the dashboard":   {text: body, holding: "| " + inCell + " | 1 | 3 |", cells: 3},
		"the flake in the job summary": {text: summary, holding: "| " + inCell + " | 1 |", cells: 2},
	}
	for what, want := range rows {
		found := false
		for row := range strings.SplitSeq(want.text, "\n") {
			if !strings.Contains(row, want.holding) {
				continue
			}
			found = true
			if got := cells(row); got != want.cells {
				t.Errorf("%s has %d cells, want %d: %s", what, got, want.cells, row)
			}
		}
		if !found {
			t.Errorf("%s does not hold %q:\n%s", what, want.holding, want.text)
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

// GitHub's web editor submits a body with CRLF line ends: the boxes are read
// the same, and unticking them keeps the line ends.
func TestTickedBoxesAreReadFromABodyWithCRLFLineEnds(t *testing.T) {
	t.Parallel()
	body := strings.Join([]string{
		"### Controls",
		"",
		"- [x] Reconcile now <!-- mq:action=reconcile -->",
		"- [ ] Freeze the queue <!-- mq:action=freeze -->",
		"- [X] Requeue #9 <!-- mq:action=requeue pr=9 -->",
		"- [x] Launch <!-- mq:action=launch -->",
		"",
	}, "\r\n")
	ticked, unknown := domain.TickedBoxes(body)
	if want := []domain.Box{{Action: "reconcile"}, {Action: "requeue", PullRequest: 9}}; !slices.Equal(ticked, want) {
		t.Errorf("ticked = %v", ticked)
	}
	if want := []string{"- [x] Launch <!-- mq:action=launch -->"}; !slices.Equal(unknown, want) {
		t.Errorf("unknown = %q", unknown)
	}
	want := strings.NewReplacer("[x]", "[ ]", "[X]", "[ ]").Replace(body)
	if unticked := domain.UntickBoxes(body); unticked != want {
		t.Errorf("unticked = %q, want %q", unticked, want)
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

// A pull request is offered for requeueing only while its newest exit is an
// eviction: once it landed or was withdrawn, there is nothing to requeue.
func TestTheDashboardOffersToRequeueOnlyAPullRequestWhoseNewestExitIsAnEviction(t *testing.T) {
	t.Parallel()
	evicted := func(reason domain.EvictionReason, ago time.Duration) domain.Exit {
		return domain.Exit{PullRequest: 5, Kind: domain.ExitEvicted, Reason: reason.Text(),
			QueuedAt: at(ago + 10*time.Minute), At: at(ago), Title: "Change 5", Author: "alice"}
	}
	cases := map[string]struct {
		history []domain.Exit
		want    string
	}{
		"evicted-then-landed": {history: []domain.Exit{evicted(domain.EvictedConflict, 50*time.Minute),
			{PullRequest: 5, Kind: domain.ExitLanded, QueuedAt: at(40 * time.Minute), At: at(20 * time.Minute),
				Batch: 2, BatchSize: 1, TestedSince: at(30 * time.Minute), Title: "Change 5", Author: "alice"}}},
		"evicted-then-withdrawn": {history: []domain.Exit{evicted(domain.EvictedConflict, 50*time.Minute),
			{PullRequest: 5, Kind: domain.ExitWithdrawn, Reason: domain.WithdrawnClosed.Text(),
				QueuedAt: at(40 * time.Minute), At: at(20 * time.Minute), Title: "Change 5", Author: "alice"}}},
		"evicted-twice": {history: []domain.Exit{evicted(domain.EvictedConflict, 50*time.Minute),
			evicted(domain.EvictedFailedAlone, 20*time.Minute)}, want: domain.EvictedFailedAlone.Text()},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newDashboardWorld()
			w.state.History = tc.history
			body := domain.Dashboard(w.settings, w.state, w.snapshot, domain.PriorityThenFIFO{}, dashboardNow)
			if requeues := strings.Count(body, "mq:action=requeue"); requeues != map[bool]int{true: 1, false: 0}[tc.want != ""] {
				t.Fatalf("%d requeue boxes in:\n%s", requeues, body)
			}
			if tc.want != "" && !strings.Contains(body, "Requeue [#5](https://github.com/o/r/pull/5) Change 5: "+tc.want) {
				t.Fatalf("missing the newest eviction in:\n%s", body)
			}
			golden(t, "dashboard-"+name, body)
		})
	}
}

// The dashboard is rewritten at once when anything but its times changed,
// and at most every five minutes when only they did. Its "Updated" stamp
// moves on every reconcile, so it counts as neither: an idle queue's
// dashboard is never rewritten.
func TestTheDashboardIsRewrittenAtOnceForAChangeAndEveryFewMinutesForItsTimes(t *testing.T) {
	t.Parallel()
	reconcileAt := func(f *fixture, now string) bool {
		t.Helper()
		f.snapshot.Now = now
		plan, _ := f.plan()
		f.state = plan.State
		return slices.ContainsFunc(plan.Actions, func(action domain.Action) bool {
			_, ok := action.(domain.WriteDashboard)
			return ok
		})
	}
	withDashboard := func() *fixture {
		f := newFixture(t)
		f.settings.Dashboard, f.settings.DashboardLabel = true, "merge-queue:dashboard"
		return f
	}

	t.Run("a queue whose times moved", func(t *testing.T) {
		t.Parallel()
		f := withDashboard()
		f.queued(1)
		f.batch(&pending, 1)
		if !reconcileAt(f, "2026-01-01T00:10:00Z") {
			t.Fatal("the first reconcile does not write the dashboard")
		}
		if reconcileAt(f, "2026-01-01T00:11:00Z") {
			t.Fatal("a minute later, with only the times moved, the dashboard is rewritten")
		}
		stable, times := f.state.DashboardDigest, f.state.DashboardTimesDigest
		if !reconcileAt(f, "2026-01-01T00:15:00Z") {
			t.Fatal("five minutes later the moved times are not written")
		}
		if f.state.DashboardDigest != stable || f.state.DashboardTimesDigest == times {
			t.Fatalf("digests %s/%s became %s/%s", stable, times, f.state.DashboardDigest, f.state.DashboardTimesDigest)
		}
	})

	t.Run("a queue that changed", func(t *testing.T) {
		t.Parallel()
		f := withDashboard()
		f.queued(1)
		f.batch(&pending, 1)
		reconcileAt(f, "2026-01-01T00:10:00Z")
		f.state.Entries[2] = &domain.Entry{PullRequest: 2, QueuedHead: "h2", QueuedAt: "2026-01-01T00:10:30Z"}
		f.pullRequest(2)
		if !reconcileAt(f, "2026-01-01T00:11:00Z") {
			t.Fatal("a newly queued entry is not written at once")
		}
	})

	t.Run("an idle queue", func(t *testing.T) {
		t.Parallel()
		f := withDashboard()
		reconcileAt(f, "2026-01-01T00:10:00Z")
		for _, now := range []string{"2026-01-01T00:20:00Z", "2026-01-01T01:00:00Z"} {
			if reconcileAt(f, now) {
				t.Fatalf("an idle queue's dashboard is rewritten at %s", now)
			}
		}
	})
}
