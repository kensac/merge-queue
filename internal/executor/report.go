package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/statestore"
)

// ReconcileAndReport reconciles once and reports to out and to the job
// summary (when summary is not nil). It returns whether the reconcile
// failed.
func (e *Executor) ReconcileAndReport(ctx context.Context, out, summary io.Writer) bool {
	report, err := e.Reconcile(ctx)
	if errors.Is(err, statestore.ErrConflict) {
		// Another reconcile wrote first. Everything this one did is
		// idempotent; the next reconciles from the state that won.
		slog.Warn("the state changed under this reconcile, leaving it to the next", "error", err)
		return false
	}
	if err != nil {
		// Also to the output and the job summary, where whoever looks at a
		// failed run reads first: some failures (a refused token) need them.
		slog.Error("reconcile failed", "error", err)
		fmt.Fprintf(out, "Error: %v\n", err)
		if summary != nil {
			fmt.Fprintf(summary, "**Error:** %v\n", err)
		}
		return true
	}
	base := e.settings().Base
	writeReport(report, base, e.DryRun, out)
	if summary != nil {
		writeSummary(report, base, summary)
	}
	return len(report.Errors) > 0
}

func joinCheckNames(names []domain.CheckName) string {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = string(name)
	}
	return strings.Join(parts, ", ")
}

// openByHand is how a batch waiting for its pull request gets one: the
// reader of a run log has the branch and nothing else.
func openByHand(branch, base domain.BranchName) string {
	return fmt.Sprintf("set the action's pull-request-token, or open it with "+
		"`gh pr create --base %s --head %s --fill`", base, branch)
}

func writeReport(report *Report, base domain.BranchName, dryRun bool, out io.Writer) {
	var b strings.Builder
	fmt.Fprintf(&b, "Check requirements: %s\n", joinCheckNames(report.Requirements))
	fmt.Fprintf(&b, "Capacity: %d batches (%s)\n", report.Capacity, report.CapacityReason)
	if len(report.Events) == 0 {
		b.WriteString("Events: none\n")
	} else {
		b.WriteString("Events:\n")
	}
	for _, line := range report.Events {
		fmt.Fprintf(&b, "  - %s\n", line)
	}
	for _, branch := range report.AwaitingPullRequest {
		fmt.Fprintf(&b, "Waiting: %s needs a batch pull request into the base to start its checks: %s\n",
			branch, openByHand(branch, base))
	}
	for _, line := range report.Errors {
		fmt.Fprintf(&b, "Error: %s\n", line)
	}
	for _, line := range report.Warnings {
		fmt.Fprintf(&b, "Warning: %s\n", line)
	}
	if len(report.Writes) == 0 {
		b.WriteString("Actions: none\n")
	} else {
		b.WriteString("Actions:\n")
	}
	would := ""
	if dryRun {
		would = "would "
	}
	for _, line := range report.Writes {
		fmt.Fprintf(&b, "  - %s%s\n", would, line)
	}
	_, _ = io.WriteString(out, b.String())
}

func writeSummary(report *Report, base domain.BranchName, out io.Writer) {
	var b strings.Builder
	b.WriteString("## Merge queue\n\n")
	fmt.Fprintf(&b, "Check requirements: %s\n\n", joinCheckNames(report.Requirements))
	fmt.Fprintf(&b, "Capacity: %d batches (%s)\n\n", report.Capacity, report.CapacityReason)
	events := report.Events
	if len(events) == 0 {
		events = []string{"nothing happened"}
	}
	for _, line := range events {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	for _, branch := range report.AwaitingPullRequest {
		fmt.Fprintf(&b, "\n**Waiting:** `%s` needs a batch pull request into the base to start its checks: %s\n",
			branch, openByHand(branch, base))
	}
	for _, line := range report.Errors {
		fmt.Fprintf(&b, "\n**Error:** %s\n", line)
	}
	for _, line := range report.Warnings {
		fmt.Fprintf(&b, "\n**Warning:** %s\n", line)
	}
	if report.Analytics != "" {
		b.WriteString("\n" + report.Analytics)
	}
	_, _ = io.WriteString(out, b.String())
}
