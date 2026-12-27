package domain

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DashboardMarker marks the dashboard issue's body.
const DashboardMarker = "<!-- merge-queue-dashboard -->"

// AnalyticsWindow is the history analytics sum up. The dashboard's "landed
// this week" badge and "Flaky checks this week" section say it in words, so
// they change with it.
const AnalyticsWindow = 7 * day

// ChartDays is how many days the dashboard's charts cover.
const ChartDays = 14

// dashboardRefresh is how often the dashboard is rewritten when only its
// times moved (elapsed, waiting, an ETA); anything else rewrites it at once.
const dashboardRefresh = 5 * time.Minute

// etaSampleBatches is how many of the most recently landed batches a batch's
// ETA is taken from: enough that their median ignores a slow one, few enough
// that it follows a change in how long the checks take.
const etaSampleBatches = 20

// etaImminent is the time left under which an ETA reads "any minute": the
// dashboard's times are to the minute.
const etaImminent = time.Minute

// recentExits is how many rows Recently landed and Evicted list at most, so
// the issue stays short enough to read.
const recentExits = 10

// The badges' colours, as shields.io takes them: green for an open queue and
// for what landed, blue for a frozen queue, and shields.io's own
// "informational" for a plain figure.
const (
	badgeGreen = "2ea44f"
	badgeBlue  = "1d76db"
	badgePlain = "informational"
)

// The dashboard's boxes. Each carries a hidden marker naming what ticking it
// does, and for some the pull request it does it to.
const (
	BoxReconcile = "reconcile"
	BoxFreeze    = "freeze"
	BoxUnfreeze  = "unfreeze"
	BoxRequeue   = "requeue"
	BoxDequeue   = "dequeue"
	BoxHotfix    = "hotfix"
)

// boxKinds are the boxes the queue acts on, and whether each needs a pull
// request.
var boxKinds = map[string]bool{
	BoxReconcile: false, BoxFreeze: false, BoxUnfreeze: false,
	BoxRequeue: true, BoxDequeue: true, BoxHotfix: true,
}

// pullRequestNumberBits is the size of the numbers a box's marker may name:
// GitHub numbers issues and pull requests in 32 bits (GraphQL's Int).
const pullRequestNumberBits = 32

// Box is a ticked box on the dashboard: what to do, and to which pull request.
type Box struct {
	Action      string
	PullRequest PullRequestNumber
}

func boxMarker(action string, number PullRequestNumber) string {
	if number == 0 {
		return fmt.Sprintf("<!-- mq:action=%s -->", action)
	}
	return fmt.Sprintf("<!-- mq:action=%s pr=%d -->", action, number)
}

// boxLine is a line holding one of the dashboard's boxes, such as
//
//   - [x] Requeue #9 <!-- mq:action=requeue pr=9 -->
//
// open is the line up to the tick, tick the space or x in the box, and rest
// the line after it, which holds the marker's action and pull request.
var boxLine = regexp.MustCompile(
	`(?m)^(?P<open>\s*[-*] \[)(?P<tick>[ xX])(?P<rest>\] .*<!-- mq:action=(?P<action>[a-z]+)(?: pr=(?P<pr>\d+))? -->.*)$`)

// Where boxLine's groups are in a match.
var (
	boxTick        = boxLine.SubexpIndex("tick")
	boxAction      = boxLine.SubexpIndex("action")
	boxPullRequest = boxLine.SubexpIndex("pr")
)

// unticked is a boxLine with its box empty.
const unticked = "${open} ${rest}"

// TickedBoxes are the boxes ticked in a dashboard's body, in order and once
// each, and the markers of ticked boxes the queue does not know.
func TickedBoxes(body string) (ticked []Box, unknown []string) {
	for _, match := range boxLine.FindAllStringSubmatch(body, -1) {
		if match[boxTick] == " " {
			continue
		}
		action := match[boxAction]
		needsPullRequest, known := boxKinds[action]
		// No pull request in the marker leaves the number 0, which is none. A
		// number too large to be a pull request's makes the box unknown: it
		// must not read as the largest number there is.
		number, err := strconv.ParseInt(match[boxPullRequest], 10, pullRequestNumberBits)
		tooLarge := match[boxPullRequest] != "" && err != nil
		if !known || tooLarge || needsPullRequest != (number > 0) {
			unknown = append(unknown, strings.TrimSpace(match[0]))
			continue
		}
		box := Box{Action: action, PullRequest: PullRequestNumber(number)}
		if !slices.Contains(ticked, box) {
			ticked = append(ticked, box)
		}
	}
	return ticked, unknown
}

// UntickBoxes is a dashboard's body with every box of the queue's unticked.
func UntickBoxes(body string) string {
	return boxLine.ReplaceAllString(body, unticked)
}

// dashboardRender is how much of what moves with the clock a render of the
// dashboard holds.
type dashboardRender int

const (
	// renderStable leaves out everything that moves with the clock alone,
	// for telling whether anything else changed.
	renderStable dashboardRender = iota
	// renderTimes holds the times (elapsed, waiting, ETAs) but not the
	// Updated stamp, which moves every reconcile, for telling whether the
	// times changed.
	renderTimes
	// renderFull is the body to post.
	renderFull
)

// dashboard renders the dashboard issue's body.
type dashboard struct {
	r         *Reconciliation
	now       time.Time
	analytics Analytics
	render    dashboardRender
	b         strings.Builder
}

func (r *Reconciliation) renderDashboard(now time.Time, analytics Analytics, render dashboardRender) string {
	d := &dashboard{r: r, now: now, analytics: analytics, render: render}
	d.header()
	d.controls()
	d.batches()
	d.queue()
	d.landed()
	d.evicted()
	d.flakes()
	d.windowSummary()
	d.charts()
	d.footer()
	return d.b.String()
}

func (d *dashboard) line(format string, args ...any) {
	fmt.Fprintf(&d.b, format, args...)
	d.b.WriteString("\n")
}

func (d *dashboard) link(number PullRequestNumber) string {
	if d.r.snapshot.Repository == "" {
		return number.String()
	}
	return fmt.Sprintf("[%s](%s)", number, pullRequestURL(d.r.snapshot.Repository, number))
}

// since is how long ago at was, to the minute; "" when the render leaves out
// what moves with the clock.
func (d *dashboard) since(at string) string {
	when, err := time.Parse(time.RFC3339, at)
	if err != nil || d.render == renderStable {
		return ""
	}
	return humanDuration(d.now.Sub(when))
}

// withinWindow is whether at is in the analytics window before now.
func (d *dashboard) withinWindow(at string) bool {
	when, err := time.Parse(time.RFC3339, at)
	return err == nil && d.now.Sub(when) <= d.analytics.Window
}

// badgeEscaper doubles what shields.io reads as a separator or a space in a
// badge's text.
var badgeEscaper = strings.NewReplacer("-", "--", "_", "__")

// badge is a static shields.io badge: label, message, colour.
func badge(label, message, colour string) string {
	escape := func(s string) string {
		return strings.ReplaceAll(url.PathEscape(badgeEscaper.Replace(s)), "%2F", "/")
	}
	return fmt.Sprintf("![%s: %s](https://img.shields.io/badge/%s-%s-%s)", label, message, escape(label), escape(message), colour)
}

func (d *dashboard) header() {
	r := d.r
	d.line(DashboardMarker)
	updated := "Updated"
	if d.render == renderFull {
		updated += " " + d.now.UTC().Format("2006-01-02 15:04 MST")
	}
	d.line("<sub>%s. The queue keeps this issue up to date: tick a box below to act on it.</sub>", updated)
	d.line("")
	analytics := d.analytics
	state, colour := "open", badgeGreen
	if len(r.snapshot.Freezes) > 0 {
		state, colour = "frozen", badgeBlue
	}
	waiting := 0
	for _, number := range r.state.QueuedEntries() {
		if r.state.BatchHolding(number) == nil {
			waiting++
		}
	}
	median := "-"
	if analytics.MedianWait > 0 {
		median = humanDuration(analytics.MedianWait)
	}
	d.line("%s %s %s %s %s", badge("queue", state, colour),
		badge("waiting", strconv.Itoa(waiting), badgePlain),
		badge("testing", fmt.Sprintf("%d %s", len(r.state.Batches), plural(len(r.state.Batches), "batch", "batches")), badgePlain),
		badge("landed this week", strconv.Itoa(analytics.Landed), badgeGreen),
		badge("median wait", median, badgePlain))
	if len(r.snapshot.Freezes) > 0 {
		d.line("")
		d.line("> [!WARNING]")
		// Escaped like every other title here: a freezing issue's title is
		// its author's to edit, and a line of it must not read as a box.
		d.line("> %s", escapeCell(FreezeNote(r.snapshot.Freezes)))
	}
	d.line("")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (d *dashboard) controls() {
	d.line("### Controls")
	d.line("")
	d.line("- [ ] Reconcile now %s", boxMarker(BoxReconcile, 0))
	if freezes := d.r.snapshot.Freezes; len(freezes) > 0 {
		issues := make([]string, len(freezes))
		for i, freeze := range freezes {
			issues[i] = freeze.Issue.String()
		}
		d.line("- [ ] Unfreeze the queue (frozen by %s) %s", strings.Join(issues, ", "), boxMarker(BoxUnfreeze, 0))
	} else {
		d.line("- [ ] Freeze the queue: keep testing, land nothing %s", boxMarker(BoxFreeze, 0))
	}
	d.line("")
}

// checkEmoji is a check's state at a glance.
func checkEmoji(state CheckState) string {
	switch state {
	case CheckPassed:
		return "✅"
	case CheckFailed:
		return "❌"
	case CheckCancelled:
		return "⏹️"
	}
	return "⏳"
}

// batchDurations are how long the most recently landed batches took, from
// formed to landed, newest first.
func batchDurations(state *State) []time.Duration {
	seen := map[BatchID]bool{}
	var durations []time.Duration
	for i := len(state.History) - 1; i >= 0 && len(durations) < etaSampleBatches; i-- {
		exit := state.History[i]
		if exit.Kind != ExitLanded || exit.TestedSince == "" || seen[exit.Batch] {
			continue
		}
		seen[exit.Batch] = true
		if took, ok := exit.tested(); ok && took > 0 {
			durations = append(durations, took)
		}
	}
	return durations
}

func (d *dashboard) batches() {
	r := d.r
	d.line("### Testing now")
	d.line("")
	if len(r.state.Batches) == 0 {
		d.line("No batch is testing.")
		d.line("")
		return
	}
	typical := median(batchDurations(r.state))
	d.line("| Batch | Pull requests | Checks | Elapsed | ETA |")
	d.line("|---|---|---|---|---|")
	for _, batch := range r.state.Batches {
		name := fmt.Sprintf("**%d**", batch.ID)
		if number := r.snapshot.BatchPullRequests[batch.Branch]; number != 0 && r.snapshot.Repository != "" {
			name = fmt.Sprintf("[**%d**](%s)", batch.ID, pullRequestURL(r.snapshot.Repository, number))
		}
		entries := make([]string, len(batch.Entries))
		for i, number := range batch.Entries {
			entries[i] = d.link(number)
		}
		members := strings.Join(entries, ", ")
		// A batch is formed with at least one entry and never loses one (an
		// entry that departs abandons it), so it has a first; a batch's
		// entries are all of one lane.
		if lane := r.laneOfPullRequest(batch.Entries[0]); lane != "" {
			members += fmt.Sprintf("<br><sub>lane %s</sub>", string(lane))
		}
		d.line("| %s | %s | %s | %s | %s |", name, members, d.checks(batch), d.since(batch.CreatedAt), d.eta(batch, typical))
	}
	d.line("")
}

// checks is a batch's required checks, each with its state and a link to
// its run, and how many passed.
func (d *dashboard) checks(batch *Batch) string {
	verdict, judged := d.r.snapshot.BatchVerdicts[batch.ID]
	required := d.r.snapshot.Requirements
	if !judged || len(required) == 0 {
		return "starting"
	}
	passed := 0
	var each []string
	for _, requirement := range required {
		check, reported := verdict.Newest[requirement.Name]
		state := CheckRunning
		if reported {
			state = check.State
		}
		if state == CheckPassed {
			passed++
		}
		label := fmt.Sprintf("%s %s", checkEmoji(state), escapeLinkLabel(string(requirement.Name)))
		if reported && check.Link != "" {
			label = fmt.Sprintf("[%s](%s)", label, check.Link)
		}
		each = append(each, label)
	}
	return fmt.Sprintf("**%d/%d**<br>%s", passed, len(required), strings.Join(each, "<br>"))
}

// eta is when a batch should land, from how long recent batches took.
func (d *dashboard) eta(batch *Batch, typical time.Duration) string {
	formed, err := time.Parse(time.RFC3339, batch.CreatedAt)
	if d.render == renderStable {
		return ""
	}
	if err != nil || typical == 0 {
		return "-"
	}
	left := typical - d.now.Sub(formed)
	if left <= etaImminent {
		return "any minute"
	}
	return "~" + humanDuration(left)
}

// waitingRow is an entry waiting for a batch: its place in the serving
// order, and the pull request it is stacked on, if any.
type waitingRow struct {
	position  int
	number    PullRequestNumber
	stackedOn PullRequestNumber
}

// waitingRows are the entries of the serving order that no batch holds.
func (d *dashboard) waitingRows(order []PullRequestNumber) (rows []waitingRow, stacked bool) {
	r := d.r
	batched := map[PullRequestNumber]bool{}
	for _, batch := range r.state.Batches {
		for _, number := range batch.Entries {
			batched[number] = true
		}
	}
	for i, number := range order {
		if batched[number] {
			continue
		}
		row := waitingRow{position: i + 1, number: number, stackedOn: r.stackedOn(r.snapshot.PullRequests[number])}
		stacked = stacked || row.stackedOn != 0
		rows = append(rows, row)
	}
	return rows, stacked
}

func (d *dashboard) queue() {
	r := d.r
	order := servingOrder(r.state, r.ordering)
	rows, stacked := d.waitingRows(order)
	d.line("### Queue")
	d.line("")
	if len(rows) == 0 {
		d.line("Nothing waits for a batch.")
	} else {
		lanes := r.settings.lanesOn()
		header, rule := "| # | Pull request |", "|--:|---|"
		if lanes {
			header, rule = header+" Lane |", rule+"---|"
		}
		header, rule = header+" Priority |", rule+"---|"
		if stacked {
			header, rule = header+" Stacked on |", rule+"---|"
		}
		d.line("%s Waiting |", header)
		d.line("%s--:|", rule)
		for _, waiting := range rows {
			entry := r.state.Entries[waiting.number]
			pullRequest := r.snapshot.PullRequests[waiting.number]
			row := fmt.Sprintf("| %d | %s |", waiting.position, d.describe(waiting.number, pullRequest))
			if lanes {
				row += fmt.Sprintf(" %s |", string(r.laneOfPullRequest(waiting.number)))
			}
			row += fmt.Sprintf(" %s |", d.priority(entry))
			if stacked {
				parent := ""
				if waiting.stackedOn != 0 {
					parent = d.link(waiting.stackedOn)
				}
				row += fmt.Sprintf(" %s |", parent)
			}
			if pullRequest != nil && pullRequest.OwnVerdict.Outcome != Passed {
				row += fmt.Sprintf(" %s, own checks %s |", d.since(entry.QueuedAt), pullRequest.OwnVerdict.Describe())
			} else {
				row += fmt.Sprintf(" %s |", d.since(entry.QueuedAt))
			}
			d.line("%s", row)
		}
	}
	d.line("")
	if len(order) == 0 {
		return
	}
	d.line("<details><summary>Act on a queued pull request</summary>")
	d.line("")
	for _, number := range order {
		name := number.String()
		if pullRequest := r.snapshot.PullRequests[number]; pullRequest != nil && pullRequest.Title != "" {
			name += " (" + escapeCell(pullRequest.Title) + ")"
		}
		d.line("- [ ] Remove %s from the queue %s", name, boxMarker(BoxDequeue, number))
		if r.state.Entries[number].Priority != UrgentPriority {
			d.line("- [ ] Make %s a hotfix %s", name, boxMarker(BoxHotfix, number))
		}
	}
	d.line("")
	d.line("</details>")
	d.line("")
}

// describe is a pull request's link, title and author.
func (d *dashboard) describe(number PullRequestNumber, pullRequest *PullRequest) string {
	if pullRequest == nil {
		return d.link(number)
	}
	return d.titled(number, pullRequest.Title, pullRequest.Author)
}

// titled is a pull request's link, title and author. The author is a bare
// login, not a mention: GitHub notifies and subscribes whoever an issue's
// body mentions, and the dashboard is rewritten all day.
func (d *dashboard) titled(number PullRequestNumber, title, author string) string {
	text := d.link(number)
	if title != "" {
		text += " " + escapeCell(title)
	}
	if author != "" {
		text += fmt.Sprintf("<br><sub>%s</sub>", escapeCell(author))
	}
	return text
}

var (
	cellEscaper      = strings.NewReplacer("|", `\|`, "<", "&lt;", ">", "&gt;", "\n", " ")
	linkLabelEscaper = strings.NewReplacer("[", `\[`, "]", `\]`)
)

// escapeCell keeps text from breaking a table row or rendering as markup.
// Titles, logins and check names are whatever their authors typed.
func escapeCell(text string) string {
	return cellEscaper.Replace(text)
}

// escapeLinkLabel is escapeCell for text that may also be a link's label,
// which a square bracket would end early.
func escapeLinkLabel(text string) string {
	return linkLabelEscaper.Replace(escapeCell(text))
}

// priority names an entry's priority: hotfix, a level's name, or its number.
func (d *dashboard) priority(entry *Entry) string {
	if entry.Priority == UrgentPriority {
		return "🔥 hotfix"
	}
	for _, name := range sortedKeys(d.r.settings.PriorityLevels) {
		if d.r.settings.PriorityLevels[name] == entry.Priority {
			return name
		}
	}
	if entry.Priority == 0 {
		return "normal"
	}
	return strconv.Itoa(entry.Priority)
}

func (d *dashboard) landed() {
	var landed []Exit
	for i := len(d.r.state.History) - 1; i >= 0 && len(landed) < recentExits; i-- {
		if exit := d.r.state.History[i]; exit.Kind == ExitLanded && d.withinWindow(exit.At) {
			landed = append(landed, exit)
		}
	}
	if len(landed) == 0 {
		return
	}
	d.line("<details><summary><b>Recently landed</b> (%d)</summary>", len(landed))
	d.line("")
	d.line("| Pull request | Batch | In the queue | Landed |")
	d.line("|---|--:|--:|--:|")
	for _, exit := range landed {
		inQueue := ""
		if wait, ok := exit.wait(); ok {
			inQueue = humanDuration(wait)
		}
		ago := d.since(exit.At)
		if ago != "" {
			ago += " ago"
		}
		d.line("| %s | %d | %s | %s |", d.titled(exit.PullRequest, exit.Title, exit.Author), exit.Batch, inQueue, ago)
	}
	d.line("")
	d.line("</details>")
	d.line("")
}

// evicted offers to requeue the pull requests evicted in the analytics
// window that have not come back since: an eviction is shown only while it
// is its pull request's newest exit and the pull request is not queued.
func (d *dashboard) evicted() {
	var evicted []Exit
	seen := map[PullRequestNumber]bool{}
	for i := len(d.r.state.History) - 1; i >= 0 && len(evicted) < recentExits; i-- {
		exit := d.r.state.History[i]
		newest := !seen[exit.PullRequest]
		seen[exit.PullRequest] = true
		if newest && exit.Kind == ExitEvicted && d.withinWindow(exit.At) && d.r.state.Entries[exit.PullRequest] == nil {
			evicted = append(evicted, exit)
		}
	}
	if len(evicted) == 0 {
		return
	}
	d.line("### Evicted")
	d.line("")
	for _, exit := range evicted {
		title := ""
		if exit.Title != "" {
			title = " " + escapeCell(exit.Title)
		}
		ago := d.since(exit.At)
		if ago != "" {
			ago = ", " + ago + " ago"
		}
		d.line("- [ ] Requeue %s%s: %s%s %s", d.link(exit.PullRequest), title, exit.Reason, ago, boxMarker(BoxRequeue, exit.PullRequest))
	}
	d.line("")
}

func (d *dashboard) flakes() {
	byCheck := d.analytics.Flakes
	if len(byCheck) == 0 {
		return
	}
	d.line("<details><summary><b>Flaky checks this week</b> (%d)</summary>", len(byCheck))
	d.line("")
	d.line("Failed on a batch, then passed when the queue retried them.")
	d.line("")
	d.line("| Check | Flakes | Last on batch |")
	d.line("|---|--:|--:|")
	for _, check := range sortedKeys(byCheck) {
		d.line("| %s | %d | %d |", escapeCell(string(check)), byCheck[check].Count, byCheck[check].Last)
	}
	d.line("")
	d.line("</details>")
	d.line("")
}

// windowSummary sums up the analytics window: the summary table, and the
// evictions by reason. The flakes have their own section. A window with no
// exits has nothing to sum up; the header's badges carry the live counts.
func (d *dashboard) windowSummary() {
	a := d.analytics
	if a.Landed+a.Evicted+a.Withdrawn == 0 {
		return
	}
	d.line("<details><summary><b>The last %s</b></summary>", humanDuration(a.Window))
	d.line("")
	d.b.WriteString(a.Summary())
	d.b.WriteString(a.EvictionReasons())
	d.line("")
	d.line("</details>")
	d.line("")
}

// chartDay is one UTC day of the charts: the landings on it, and how long
// each of them waited.
type chartDay struct {
	date     time.Time
	landings int
	waits    []time.Duration
}

// dailyLandings are the last ChartDays UTC days up to now's, oldest first,
// with what landed on each, and whether anything landed on any.
func dailyLandings(history []Exit, now time.Time) (days []chartDay, landed bool) {
	today := now.UTC().Truncate(day)
	days = make([]chartDay, ChartDays)
	for i := range days {
		days[i].date = today.AddDate(0, 0, i-(ChartDays-1))
	}
	for _, exit := range history {
		at, err := time.Parse(time.RFC3339, exit.At)
		if exit.Kind != ExitLanded || err != nil {
			continue
		}
		index := ChartDays - 1 - int(today.Sub(at.UTC().Truncate(day))/day)
		if index < 0 || index >= ChartDays {
			continue
		}
		landed = true
		days[index].landings++
		if wait, ok := exit.wait(); ok {
			days[index].waits = append(days[index].waits, wait)
		}
	}
	return days, landed
}

// charts are the last ChartDays days' landings and median waits, as
// GitHub renders mermaid. A day on which nothing landed plots a wait of 0:
// mermaid's xychart cannot leave a point out, so 0 stands for none.
func (d *dashboard) charts() {
	days, landed := dailyLandings(d.r.state.History, d.now)
	if !landed {
		return
	}
	labels := make([]string, len(days))
	landings := make([]int, len(days))
	minutes := make([]int, len(days))
	for i, each := range days {
		labels[i] = strconv.Quote(each.date.Format("01-02"))
		landings[i] = each.landings
		minutes[i] = int(median(each.waits) / time.Minute)
	}
	d.line("<details><summary><b>The last %d days</b></summary>", ChartDays)
	d.line("")
	d.chart("Pull requests landed per day", "Landed", "bar", labels, landings)
	d.chart("Median wait per day (minutes)", "Minutes", "line", labels, minutes)
	d.line("</details>")
	d.line("")
}

// chart is one mermaid xychart of a value per label, drawn with mark (bar or
// line). Its y-axis ends at the largest value, and at 1 when all are 0, so
// the axis always spans something.
func (d *dashboard) chart(title, axis, mark string, labels []string, values []int) {
	plotted := make([]string, len(values))
	for i, value := range values {
		plotted[i] = strconv.Itoa(value)
	}
	d.line("```mermaid")
	d.line("xychart-beta")
	d.line("    title %q", title)
	d.line("    x-axis [%s]", strings.Join(labels, ", "))
	d.line("    y-axis %q 0 --> %d", axis, max(1, slices.Max(values)))
	d.line("    %s [%s]", mark, strings.Join(plotted, ", "))
	d.line("```")
	d.line("")
}

func (d *dashboard) footer() {
	d.line("---")
	d.line("<sub>Queue a pull request with the `%s` label (`%s` puts it first) or `/queue` in a comment. "+
		"Tick a box above and the queue acts on it within a minute, then unticks it; only people who can write "+
		"to the repository can tick boxes that act. Do not edit the rest: the queue rewrites this issue.</sub>",
		d.r.settings.QueueLabel, d.r.settings.HotfixLabel)
}

// writeDashboard rewrites the dashboard issue when it changed: at once when
// anything but the times did, and at most every few minutes for the times.
func (r *Reconciliation) writeDashboard() {
	if !r.settings.Dashboard {
		return
	}
	now, err := time.Parse(time.RFC3339, r.snapshot.Now)
	if err != nil {
		return
	}
	analytics := Analyze(r.state, now, AnalyticsWindow)
	stable := StatusDigest(r.renderDashboard(now, analytics, renderStable))
	times := StatusDigest(r.renderDashboard(now, analytics, renderTimes))
	written, err := time.Parse(time.RFC3339, r.state.DashboardWrittenAt)
	timesDue := err != nil || now.Sub(written) >= dashboardRefresh
	if stable == r.state.DashboardDigest && (times == r.state.DashboardTimesDigest || !timesDue) {
		return
	}
	r.state.DashboardDigest, r.state.DashboardTimesDigest, r.state.DashboardWrittenAt = stable, times, r.snapshot.Now
	r.act(WriteDashboard{Label: r.settings.DashboardLabel, Body: r.renderDashboard(now, analytics, renderFull)})
}
