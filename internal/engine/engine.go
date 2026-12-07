// Package engine is the queue's state machine, free of I/O.
//
// Each run calls, in order:
//
//  1. Sync: reconcile entries with what the pull requests now say (labels,
//     heads, drafts, their own checks). Enqueues, dequeues, and drops any
//     batch a departing entry was in.
//  2. Advance: walk the batch chain from the front. Land a green first batch
//     (through the land callback, which may be refused), bisect a failed one,
//     drop a chain whose base the base branch has moved away from.
//  3. Preempt, then NextBatch / RecordBuild in a loop: form new batches while
//     there is capacity and something is ready.
//  4. Views: what each queued pull request's status should say.
//
// Every function mutates the state it is given and returns the effects for
// the runner to perform. Nothing here talks to GitHub or git.
package engine

import (
	"fmt"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/internal/config"
	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/policy"
)

// Effect is something the runner performs on GitHub.
type Effect interface{ effect() }

// Enqueued: a pull request joined the queue.
type Enqueued struct{ PR int }

// Dequeued: a pull request left the queue (or was refused entry) without
// landing.
type Dequeued struct {
	PR           int
	Reason       model.Reason
	Detail       string
	Head         string
	CommentID    *int64
	RemoveLabels bool
}

// BatchDropped: a batch was abandoned; its entries stay queued.
type BatchDropped struct {
	Batch *model.Batch
	Why   string
}

// Landed: the base branch moved to a batch's head.
type Landed struct {
	Batch      *model.Batch
	CommentIDs map[int]*int64
	Heads      map[int]string
}

func (Enqueued) effect()     {}
func (Dequeued) effect()     {}
func (BatchDropped) effect() {}
func (Landed) effect()       {}

// Describe is one line for the run's log and summary.
func Describe(effect Effect) string {
	switch e := effect.(type) {
	case Enqueued:
		return fmt.Sprintf("enqueued #%d", e.PR)
	case Dequeued:
		detail := ""
		if e.Detail != "" {
			detail = fmt.Sprintf(" (%s)", e.Detail)
		}
		return fmt.Sprintf("removed #%d: %s%s", e.PR, e.Reason, detail)
	case BatchDropped:
		return fmt.Sprintf("dropped batch %d: %s", e.Batch.ID, e.Why)
	case Landed:
		return fmt.Sprintf("landed batch %d (%s)", e.Batch.ID, Refs(e.Batch.PRs))
	}
	return fmt.Sprintf("%v", effect)
}

// Refs is "#1, #2".
func Refs(numbers []int) string {
	parts := make([]string, len(numbers))
	for i, number := range numbers {
		parts[i] = fmt.Sprintf("#%d", number)
	}
	return strings.Join(parts, ", ")
}

// Observation is what GitHub reports this run.
//
// PRs holds every open pull request carrying a queue label and every pull
// request the state mentions, whatever its state now. Reports holds the
// required-check verdict for each batch's head, by batch id. Landed names
// batches whose head the base already contains: a run that moved the base and
// then crashed before saving its state left them behind.
type Observation struct {
	PRs     map[int]*model.PullRequest
	Main    string
	Reports map[int]model.CheckReport
	Landed  map[int]bool
}

// BuildResult is what building a batch produced: a commit per included pull
// request, and why each other candidate was skipped.
type BuildResult struct {
	Head    string
	Commits map[int]string
	// Order is the included pull requests in the order they were applied.
	Order   []int
	Skipped map[int]Skip
}

// Skip is why a candidate was left out of a batch.
type Skip struct {
	Reason model.Reason
	Detail string
}

// 1. sync -------------------------------------------------------------------

// PriorityOf is a pull request's priority from its labels.
func PriorityOf(pr *model.PullRequest, c *config.Config) int {
	if pr.Labels[c.HotfixLabel] {
		return 1
	}
	return 0
}

// AdmissionFailure is the first admission rule the pull request breaks, or "".
//
// The title and body become the landed commit's message, so a rule against
// what may appear in history is enforced here, before the commit exists.
func AdmissionFailure(pr *model.PullRequest, c *config.Config) string {
	text := pr.Title + "\n" + pr.Body
	for _, pattern := range c.RejectPatterns {
		if pattern.MatchString(text) {
			return fmt.Sprintf("matches the rule `%s`", pattern)
		}
	}
	return ""
}

type problem struct {
	reason model.Reason
	detail string
}

func ineligible(pr *model.PullRequest, c *config.Config) *problem {
	switch {
	case pr.Draft:
		return &problem{model.Draft, ""}
	case pr.Base != c.Base:
		return &problem{model.WrongBase, "it targets " + pr.Base}
	case pr.Checks.Verdict == model.Failure:
		return &problem{model.ChecksFailed, DescribeFailure(pr.Checks)}
	}
	if failure := AdmissionFailure(pr, c); failure != "" {
		return &problem{model.Admission, failure}
	}
	return nil
}

// DescribeFailure names the failing checks, linked to their runs.
func DescribeFailure(report model.CheckReport) string {
	if len(report.Failing) == 0 {
		return ""
	}
	parts := make([]string, len(report.Failing))
	for i, name := range report.Failing {
		if url := report.URLs[name]; url != "" {
			parts[i] = fmt.Sprintf("[%s](%s)", name, url)
		} else {
			parts[i] = name
		}
	}
	return "failed: " + strings.Join(parts, ", ")
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// Short is a commit's abbreviated name.
func Short(sha string) string { return short(sha) }

// Sync reconciles the entries with what the pull requests now say.
func Sync(state *model.State, observation *Observation, c *config.Config, now string) []Effect {
	var effects []Effect
	labels := c.Labels()
	// Dequeued this run: its label is only removed when the effects run, and
	// it must not be enqueued again from that same stale label.
	departed := map[int]bool{}
	for _, number := range state.Numbers() {
		entry := state.Entries[number]
		pr := observation.PRs[number]
		var found *problem
		switch {
		case pr == nil || pr.State != "OPEN":
			found = &problem{model.Closed, ""}
		case !pr.HasAny(labels...):
			found = &problem{model.Unlabelled, ""}
		case pr.Head != entry.Head:
			found = &problem{
				model.NewPush,
				fmt.Sprintf("queued at %s, now at %s", short(entry.Head), short(pr.Head)),
			}
		default:
			found = ineligible(pr, c)
		}
		if found == nil {
			entry.Priority = PriorityOf(pr, c)
			continue
		}
		openAndLabelled := pr != nil && pr.State == "OPEN" && pr.HasAny(labels...)
		effects = append(effects, dequeue(state, number, found.reason, found.detail, openAndLabelled)...)
		departed[number] = true
	}
	for _, number := range sortedKeys(observation.PRs) {
		pr := observation.PRs[number]
		if state.Entries[number] != nil || departed[number] {
			continue
		}
		if pr.State != "OPEN" || !pr.HasAny(labels...) {
			continue
		}
		if found := ineligible(pr, c); found != nil {
			effects = append(effects, Dequeued{
				PR: number, Reason: found.reason, Detail: found.detail, Head: pr.Head, RemoveLabels: true,
			})
			continue
		}
		state.Entries[number] = &model.Entry{
			PR: number, Head: pr.Head, EnqueuedAt: now, Priority: PriorityOf(pr, c),
		}
		effects = append(effects, Enqueued{number})
	}
	return effects
}

func sortedKeys[T any](items map[int]T) []int {
	keys := make([]int, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func dequeue(state *model.State, number int, reason model.Reason, detail string, removeLabels bool) []Effect {
	var effects []Effect
	if batch := state.BatchOf(number); batch != nil {
		effects = append(effects, DropFrom(state, slices.Index(state.Batches, batch),
			fmt.Sprintf("#%d left the queue", number))...)
	}
	entry := state.Entries[number]
	delete(state.Entries, number)
	return append(effects, Dequeued{
		PR: number, Reason: reason, Detail: detail, Head: entry.Head,
		CommentID: entry.CommentID, RemoveLabels: removeLabels,
	})
}

// DropFrom drops the batch at index and every batch built on top of it.
//
// Their entries stay queued and are batched again on the next formation.
func DropFrom(state *model.State, index int, why string) []Effect {
	dropped := state.Batches[index:]
	state.Batches = slices.Clip(state.Batches[:index])
	effects := make([]Effect, len(dropped))
	for i, batch := range dropped {
		effects[i] = BatchDropped{batch, why}
	}
	return effects
}

// 2. advance ----------------------------------------------------------------

// Advance walks the batch chain from the front: lands a green first batch,
// bisects a failed one, and drops a chain the base has moved away from.
func Advance(state *model.State, observation *Observation, land func(*model.Batch) bool) []Effect {
	var effects []Effect
	main := observation.Main
	for len(state.Batches) > 0 {
		first := state.Batches[0]
		if observation.Landed[first.ID] {
			effects = append(effects, landed(state, first))
			main = first.Head
			continue
		}
		if first.Base != main {
			effects = append(effects, DropFrom(state, 0,
				fmt.Sprintf("main moved to %s outside the queue", short(main)))...)
			break
		}
		for index := 1; index < len(state.Batches); index++ {
			if state.Batches[index].Base != state.Batches[index-1].Head {
				effects = append(effects, DropFrom(state, index, "its base is no longer the batch before it")...)
				break
			}
		}
		report, reported := observation.Reports[first.ID]
		if !reported || report.Verdict == model.Pending {
			break
		}
		if report.Verdict == model.Failure {
			effects = append(effects, bisect(state, first, report)...)
			break
		}
		if !land(first) {
			break
		}
		effects = append(effects, landed(state, first))
		main = first.Head
	}
	// What this run landed is the base now: a batch formed after this must
	// build on it, not on the base the run read at the start.
	observation.Main = main
	return effects
}

func landed(state *model.State, batch *model.Batch) Landed {
	state.Batches = slices.DeleteFunc(state.Batches, func(b *model.Batch) bool { return b == batch })
	effect := Landed{Batch: batch, CommentIDs: map[int]*int64{}, Heads: map[int]string{}}
	for _, number := range batch.PRs {
		if entry := state.Entries[number]; entry != nil {
			effect.CommentIDs[number] = entry.CommentID
			effect.Heads[number] = entry.Head
			delete(state.Entries, number)
		} else {
			effect.CommentIDs[number] = nil
			effect.Heads[number] = ""
		}
	}
	return effect
}

func bisect(state *model.State, batch *model.Batch, report model.CheckReport) []Effect {
	detail := DescribeFailure(report)
	why := detail
	if why == "" {
		why = "failed"
	}
	effects := DropFrom(state, 0, fmt.Sprintf("batch %d %s", batch.ID, why))
	if len(batch.PRs) == 1 {
		return append(effects, dequeue(state, batch.PRs[0], model.FailedAlone, detail, true)...)
	}
	half := (len(batch.PRs) + 1) / 2
	for _, number := range batch.PRs {
		if entry := state.Entries[number]; entry != nil {
			if entry.BatchLimit == nil || *entry.BatchLimit > half {
				limit := half
				entry.BatchLimit = &limit
			}
		}
	}
	return effects
}

// 3. formation --------------------------------------------------------------

// ReadyEntries are the queued entries not in a batch whose own checks
// passed, in serving order.
func ReadyEntries(state *model.State, observation *Observation, ordering policy.Ordering) []*model.Entry {
	var ready []*model.Entry
	for _, entry := range ordering.Order(unbatched(state)) {
		if pr := observation.PRs[entry.PR]; pr != nil && pr.Checks.Verdict == model.Success {
			ready = append(ready, entry)
		}
	}
	return ready
}

func unbatched(state *model.State) []*model.Entry {
	var entries []*model.Entry
	for _, number := range state.Numbers() {
		if state.BatchOf(number) == nil {
			entries = append(entries, state.Entries[number])
		}
	}
	return entries
}

// Preempt makes room for a hotfix by dropping every batch that does not
// carry one.
//
// Off by default: dropping a batch throws away the CI it has already run,
// and the hotfix is first in line for the next batch either way.
func Preempt(state *model.State, observation *Observation, c *config.Config, ordering policy.Ordering) []Effect {
	if !c.HotfixPreempts || len(state.Batches) == 0 {
		return nil
	}
	waiting := slices.ContainsFunc(ReadyEntries(state, observation, ordering),
		func(entry *model.Entry) bool { return entry.Priority > 0 })
	if !waiting {
		return nil
	}
	for index, batch := range state.Batches {
		carries := slices.ContainsFunc(batch.PRs, func(number int) bool {
			return state.Entries[number] != nil && state.Entries[number].Priority > 0
		})
		if !carries {
			return DropFrom(state, index, "a hotfix is waiting")
		}
	}
	return nil
}

// Spec is the next batch to build: its base and pull requests in order.
type Spec struct {
	Base string
	PRs  []int
}

// NextBatch is the base and pull requests of the next batch to build, or
// nil when there is no capacity or nothing is ready.
func NextBatch(state *model.State, observation *Observation, c *config.Config, capacity int,
	ordering policy.Ordering, formation policy.Formation,
) *Spec {
	if len(state.Batches) >= capacity {
		return nil
	}
	chosen := formation.Form(ReadyEntries(state, observation, ordering), c.MaxBatchSize)
	if len(chosen) == 0 {
		return nil
	}
	base := observation.Main
	if len(state.Batches) > 0 {
		base = state.Batches[len(state.Batches)-1].Head
	}
	numbers := make([]int, len(chosen))
	for i, entry := range chosen {
		numbers[i] = entry.PR
	}
	return &Spec{Base: base, PRs: numbers}
}

// Allocate reserves the next batch's id and branch.
func Allocate(state *model.State, c *config.Config) (int, string) {
	id := state.NextBatch
	state.NextBatch++
	return id, fmt.Sprintf("%s%d", c.BatchBranchPrefix, id)
}

// RecordBuild records what a build produced: skipped candidates leave the
// queue, and the rest form the batch.
func RecordBuild(state *model.State, id int, branch, base string, result BuildResult, now string) []Effect {
	var effects []Effect
	for _, number := range sortedKeys(result.Skipped) {
		if state.Entries[number] != nil {
			skip := result.Skipped[number]
			effects = append(effects, dequeue(state, number, skip.Reason, skip.Detail, true)...)
		}
	}
	var included []int
	commits := map[int]string{}
	for _, number := range result.Order {
		if state.Entries[number] != nil {
			included = append(included, number)
			commits[number] = result.Commits[number]
		}
	}
	if len(included) > 0 {
		state.Batches = append(state.Batches, &model.Batch{
			ID: id, Branch: branch, Base: base, Head: result.Head,
			PRs: included, Commits: commits, CreatedAt: now,
		})
	}
	return effects
}

// 4. views ------------------------------------------------------------------

// View is what one queued pull request's status says.
type View struct {
	Position int
	Total    int
	Summary  string
	Batch    *model.Batch
	// Waiting is the pull request's own checks, when they have not passed yet.
	Waiting *model.CheckReport
}

// ServingOrder is batched pull requests first, in chain order, then the
// queue in serving order.
func ServingOrder(state *model.State, ordering policy.Ordering) []int {
	var order []int
	for _, batch := range state.Batches {
		order = append(order, batch.PRs...)
	}
	for _, entry := range ordering.Order(unbatched(state)) {
		order = append(order, entry.PR)
	}
	return order
}

// Views is every queued pull request's view.
func Views(state *model.State, observation *Observation, ordering policy.Ordering) map[int]View {
	order := ServingOrder(state, ordering)
	out := make(map[int]View, len(order))
	for _, number := range order {
		out[number] = view(state, observation, order, number)
	}
	return out
}

// ViewOf is one pull request's view, or false if it is not queued.
// The observation needs only that pull request and its batch's report.
func ViewOf(state *model.State, observation *Observation, ordering policy.Ordering, number int) (View, bool) {
	order := ServingOrder(state, ordering)
	if !slices.Contains(order, number) || observation.PRs[number] == nil {
		return View{}, false
	}
	return view(state, observation, order, number), true
}

func view(state *model.State, observation *Observation, order []int, number int) View {
	position := slices.Index(order, number) + 1
	total := len(order)
	if batch := state.BatchOf(number); batch != nil {
		text := "starting checks"
		if report, ok := observation.Reports[batch.ID]; ok {
			text = report.Describe()
		}
		return View{position, total, fmt.Sprintf("Testing in batch %d (%s)", batch.ID, text), batch, nil}
	}
	pr := observation.PRs[number]
	if pr.Checks.Verdict == model.Success {
		return View{position, total, fmt.Sprintf("Queued, position %d of %d", position, total), nil, nil}
	}
	checks := pr.Checks
	summary := fmt.Sprintf("Queued, position %d of %d; this PR's own checks are %s",
		position, total, checks.Describe())
	return View{position, total, summary, nil, &checks}
}
