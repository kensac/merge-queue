package executor_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/cli"
	"github.com/kensac/merge-queue/v2/internal/executor"
)

// clock is time that passes only when the queue sleeps, running CI as it
// does.
type clock struct {
	now   time.Time
	sleep func()
	slept time.Duration
}

func (c *clock) Now() time.Time { return c.now }

func (c *clock) Sleep(_ context.Context, d time.Duration) error {
	c.now = c.now.Add(d)
	c.slept += d
	if c.sleep != nil {
		c.sleep()
	}
	return nil
}

// main runs the command line in the clone, as the action does on Actions.
func (w *world) main(c *clock, args ...string) (int, string) {
	w.t.Helper()
	path := filepath.Join(w.remote.Clone, ".github", "merge-queue.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(w.toml), 0o644); err != nil {
		w.t.Fatal(err)
	}
	summary := filepath.Join(w.t.TempDir(), "summary.md")
	env := map[string]string{
		"GITHUB_ACTIONS":      "true",
		"GITHUB_REPOSITORY":   "o/r",
		"GITHUB_TOKEN":        "workflow-token",
		"MERGE_QUEUE_TOKEN":   "pull-request-token",
		"GITHUB_API_URL":      w.gh.URL(),
		"GITHUB_WORKFLOW_REF": "o/r/.github/workflows/merge-queue.yml@refs/heads/main",
		"GITHUB_STEP_SUMMARY": summary,
		"GITHUB_EVENT_NAME":   "schedule",
	}
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), args, cli.Env{
		Getenv: func(name string) string { return env[name] },
		Stdout: &stdout, Stderr: &stderr, Version: "test", Dir: w.remote.Clone, Clock: c,
	})
	written, _ := os.ReadFile(summary)
	return code, stdout.String() + string(written)
}

func TestAWatchLandsTheBatchItBuiltWithoutWaitingForTheSchedule(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	c := &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), sleep: w.ci}
	code, out := w.main(c, "event", "--watch-minutes", "50")
	if code != 0 {
		t.Fatalf("code = %d:\n%s", code, out)
	}
	if got := w.landed(); !slices.Equal(got, []int{1}) {
		t.Fatalf("landed = %v:\n%s", got, out)
	}
	if len(w.gh.Dispatches) != 0 || c.slept != executor.PollInterval {
		t.Fatalf("dispatches = %v, slept %v", w.gh.Dispatches, c.slept)
	}
	if !strings.Contains(out, "## Merge queue") || !strings.Contains(out, "landed batch 1 (#1)") {
		t.Fatalf("output:\n%s", out)
	}
}

// The watch polls every batch, not only the first: with optimistic landing a
// second batch that passes while the first is still testing lands both, a
// poll later rather than a ReconcileInterval later.
func TestAWatchLandsThroughALaterBatchAsSoonAsItPasses(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[checks]\noptimistic = true\n[capacity]\nmax_batch_size = 1\nmax_batch_size_reason = \"a chain\"\n")
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, file("b.txt"), label)
	// CI finishes on the second batch only: the first stays pending.
	second := func(number int) bool { return w.gh.PullRequests[number].HeadRef == "merge-queue/batch-2" }
	c := &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), sleep: func() { w.ciOn(second) }}
	code, out := w.main(c, "event", "--watch-minutes", "50")
	if code != 0 {
		t.Fatalf("code = %d:\n%s", code, out)
	}
	if got := w.landed(); !slices.Equal(got, []int{1, 2}) || len(w.gh.Landings) != 1 {
		t.Fatalf("landed %v in %d landings:\n%s", got, len(w.gh.Landings), out)
	}
	if c.slept != executor.PollInterval {
		t.Fatalf("slept %v before the landing, want one poll of %v", c.slept, executor.PollInterval)
	}
}

// With less than one part in LowRateLimitDivisor of the rate limit left, the
// watch polls every SlowPollInterval; with that much or more, or before
// GitHub said, every PollInterval.
func TestAWatchPollsSlowerWhenTheRateLimitRunsLow(t *testing.T) {
	t.Parallel()
	// The workflow token's requests an hour per repository.
	const limit = 1000
	low := limit / executor.LowRateLimitDivisor
	for _, test := range []struct {
		remaining int
		want      time.Duration
	}{
		{remaining: low - 1, want: executor.SlowPollInterval},
		{remaining: low, want: executor.PollInterval},
	} {
		t.Run(fmt.Sprint(test.remaining, " of ", limit, " left"), func(t *testing.T) {
			t.Parallel()
			w := newWorld(t, "")
			w.gh.RateLimit, w.gh.RateLimitRemaining = limit, test.remaining
			w.openPullRequest(1, file("a.txt"), label)
			c := &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), sleep: w.ci}
			code, out := w.main(c, "event", "--watch-minutes", "50")
			if code != 0 || !slices.Equal(w.landed(), []int{1}) {
				t.Fatalf("code = %d, landed = %v:\n%s", code, w.landed(), out)
			}
			if c.slept != test.want {
				t.Fatalf("slept %v before the landing, want one poll of %v", c.slept, test.want)
			}
		})
	}
}

func TestAWatchThatRunsOutOfTimeHandsOverByDispatch(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"), label)
	c := &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	code, out := w.main(c, "event", "--watch-minutes", "12")
	if code != 0 {
		t.Fatalf("code = %d:\n%s", code, out)
	}
	if !slices.Equal(w.gh.Dispatches, []string{"merge-queue.yml@main"}) {
		t.Fatalf("dispatches = %v", w.gh.Dispatches)
	}
	if c.slept != 12*time.Minute {
		t.Fatalf("slept %v, want the 12 minutes it was given", c.slept)
	}
}

func TestADryRunFromTheCommandLinePlansWithoutWriting(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.openPullRequest(1, file("a.txt"))
	code, out := w.main(&clock{}, "run", "--dry-run", "--assume-labelled", "1")
	if code != 0 || !strings.Contains(out, "would push") || !strings.Contains(out, "queued #1") {
		t.Fatalf("code = %d:\n%s", code, out)
	}
	if writes := w.gh.Writes(); len(writes) != 0 {
		t.Fatalf("writes = %v", writes)
	}
}

// A batch that passed but is held, here by a freeze, is reconciled every
// ReconcileInterval, not every poll: its verdict is settled, not changing.
func TestAWatchOverAHeldBatchReconcilesOnlyEveryReconcileInterval(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.gh.AddIssue(50, "Release", "merge-queue:freeze")
	w.openPullRequest(1, file("a.txt"), label)
	c := &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), sleep: w.ci}
	code, out := w.main(c, "event", "--watch-minutes", "12")
	if code != 0 {
		t.Fatalf("code = %d:\n%s", code, out)
	}
	if got := w.landed(); len(got) != 0 {
		t.Fatalf("landed %v while frozen", got)
	}
	// One that built the batch, one when it passed five seconds later, one
	// every ReconcileInterval after that, and one when the 12 minutes ran out.
	if reconciles := strings.Count(out, "## Merge queue"); reconciles != 5 || c.slept != 12*time.Minute {
		t.Fatalf("%d reconciles in %v, want 5 in 12m0s:\n%s", reconciles, c.slept, out)
	}
	if !slices.Equal(w.gh.Dispatches, []string{"merge-queue.yml@main"}) {
		t.Fatalf("dispatches = %v", w.gh.Dispatches)
	}
}
