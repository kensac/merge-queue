package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/store"
)

// Polling while a batch is in flight. Thirty seconds between polls: each poll
// is two API calls (the head's check runs and statuses), about 240 an hour,
// well inside the workflow token's 1,000 requests an hour per repository with
// room for the reconciles. A full reconcile at least every five minutes:
// events that arrive meanwhile wait behind this run in its concurrency group,
// and five minutes is the schedule's interval they would otherwise wait for.
const (
	PollInterval      = 30 * time.Second
	ReconcileInterval = 5 * time.Minute
)

// Clock is time for the watch loop; tests replace it.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

// RealClock is the wall clock.
type RealClock struct{}

// Now implements Clock.
func (RealClock) Now() time.Time { return time.Now() }

// Sleep implements Clock; it returns early when ctx is done.
func (RealClock) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// RunOnce reconciles once and reports the plan to out and to the job summary
// (when summary is not nil). It returns whether the run failed.
func RunOnce(ctx context.Context, run *Context, out, summary io.Writer) bool {
	plan, err := Reconcile(ctx, run)
	if errors.Is(err, store.ErrConflict) {
		// Another run saved first. Everything this run did is idempotent; the
		// next run reconciles from the state that won.
		slog.Warn("state changed under this run, leaving it to the next", "error", err)
		return false
	}
	if err != nil {
		slog.Error("reconcile failed", "error", err)
		return true
	}
	report(plan, run.Repo.DryRun, out)
	if summary != nil {
		writeSummary(plan, summary)
	}
	return len(plan.Errors) > 0
}

func report(plan *Plan, dryRun bool, out io.Writer) {
	var b strings.Builder
	fmt.Fprintf(&b, "Required checks: %s\n", strings.Join(plan.Required, ", "))
	fmt.Fprintf(&b, "Concurrent batches: %d (%s)\n", plan.Capacity, plan.CapacityReason)
	if len(plan.Effects) == 0 {
		b.WriteString("Decisions: none\n")
	} else {
		b.WriteString("Decisions:\n")
	}
	for _, line := range plan.Effects {
		fmt.Fprintf(&b, "  - %s\n", line)
	}
	for _, branch := range plan.Waiting {
		fmt.Fprintf(&b, "Waiting: %s needs a pull request into the base to start its checks\n", branch)
	}
	for _, line := range plan.Errors {
		fmt.Fprintf(&b, "Error: %s\n", line)
	}
	if len(plan.Writes) == 0 {
		b.WriteString("Writes: none\n")
	} else {
		b.WriteString("Writes:\n")
	}
	would := ""
	if dryRun {
		would = "would "
	}
	for _, line := range plan.Writes {
		fmt.Fprintf(&b, "  - %s%s\n", would, line)
	}
	_, _ = io.WriteString(out, b.String())
}

func writeSummary(plan *Plan, out io.Writer) {
	var b strings.Builder
	b.WriteString("## Merge queue\n\n")
	fmt.Fprintf(&b, "Required checks: %s\n\n", strings.Join(plan.Required, ", "))
	fmt.Fprintf(&b, "Concurrent batches: %d (%s)\n\n", plan.Capacity, plan.CapacityReason)
	effects := plan.Effects
	if len(effects) == 0 {
		effects = []string{"no decisions"}
	}
	for _, line := range effects {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	for _, branch := range plan.Waiting {
		fmt.Fprintf(&b, "\n**Waiting:** `%s` needs a pull request into the base\n", branch)
	}
	for _, line := range plan.Errors {
		fmt.Fprintf(&b, "\n**Error:** %s\n", line)
	}
	_, _ = io.WriteString(out, b.String())
}

// InFlight reports whether the saved state has a batch in flight.
func InFlight(ctx context.Context, run *Context) (bool, error) {
	state, _, err := run.Store.Load(ctx)
	if err != nil {
		return false, err
	}
	return len(state.Batches) > 0, nil
}

// WaitForFirstBatch returns when the first batch's checks finish, five
// minutes pass, or the deadline comes.
func WaitForFirstBatch(ctx context.Context, run *Context, clock Clock, deadline time.Time) error {
	state, _, err := run.Store.Load(ctx)
	if err != nil || len(state.Batches) == 0 {
		return err
	}
	head := state.Batches[0].Head
	required, err := run.Repo.Required(ctx)
	if err != nil {
		return err
	}
	until := clock.Now().Add(ReconcileInterval)
	if deadline.Before(until) {
		until = deadline
	}
	for clock.Now().Before(until) {
		if err := clock.Sleep(ctx, PollInterval); err != nil {
			return err
		}
		report, err := run.Repo.Report(ctx, head, required)
		if err != nil {
			return err
		}
		if report.Verdict != model.Pending {
			return nil
		}
	}
	return nil
}
