package domain

import (
	"fmt"
	"strings"
	"time"
)

// DashboardMarker marks the dashboard issue's body.
const DashboardMarker = "<!-- merge-queue-dashboard -->"

// AnalyticsWindow is the history analytics sum up.
const AnalyticsWindow = 7 * 24 * time.Hour

// Dashboard is the dashboard issue's body ([dashboard] issue): the queue in
// serving order, the batches testing, any freeze, and the analytics.
func Dashboard(state *State, snapshot *Snapshot, ordering Ordering, now time.Time) string {
	var b strings.Builder
	b.WriteString(DashboardMarker + "\n")
	fmt.Fprintf(&b, "The merge queue as of %s. The queue rewrites this issue; do not edit it.\n\n",
		now.UTC().Format("2006-01-02 15:04 MST"))
	if len(snapshot.Freezes) > 0 {
		b.WriteString("> [!WARNING]\n> " + FreezeNote(snapshot.Freezes) + "\n\n")
	}
	b.WriteString("### Batches testing\n\n")
	if len(state.Batches) == 0 {
		b.WriteString("None.\n")
	}
	for _, batch := range state.Batches {
		progress := "starting checks"
		if verdict, judged := snapshot.BatchVerdicts[batch.ID]; judged {
			progress = verdict.Describe()
			if link := verdict.FirstLink(); link != "" {
				progress = fmt.Sprintf("[%s](%s)", progress, link)
			}
		}
		fmt.Fprintf(&b, "- Batch %d: %s, %s", batch.ID, Numbers(batch.Entries), progress)
		if batch.Why != "" {
			fmt.Fprintf(&b, " (%s)", batch.Why)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n### Queue\n\n")
	order := servingOrder(state, ordering)
	waiting := 0
	for i, number := range order {
		if state.BatchHolding(number) != nil {
			continue
		}
		waiting++
		title := ""
		if pullRequest := snapshot.PullRequests[number]; pullRequest != nil {
			title = " " + pullRequest.Title
		}
		fmt.Fprintf(&b, "%d. %s%s (priority %d)\n", i+1, number, title, state.Entries[number].Priority)
	}
	if waiting == 0 {
		b.WriteString("Nothing waits for a batch.\n")
	}
	b.WriteString("\n" + Analyze(state, now, AnalyticsWindow).Markdown())
	return b.String()
}
