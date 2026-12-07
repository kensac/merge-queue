// Package runner performs one reconcile run: observe GitHub, step the engine,
// perform the effects.
//
// Every effect is idempotent, and the state is saved last, so a run that dies
// part way leaves nothing the next run cannot finish:
//
//   - a batch branch pushed but never recorded is an orphan, and is deleted;
//   - the base moved but the state not saved: the next run sees the base
//     already contains the first batch's head and finishes the landing;
//   - comments are found again by their marker and edited, not duplicated;
//   - a dispatched workflow is counted, so it is not dispatched twice.
//
// In a dry run every write is logged instead of made, batches are still built
// in a local worktree (so conflicts show up in the plan), and nothing is
// saved.
package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/kensac/merge-queue/internal/checks"
	"github.com/kensac/merge-queue/internal/config"
	"github.com/kensac/merge-queue/internal/engine"
	"github.com/kensac/merge-queue/internal/gitops"
	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/policy"
	"github.com/kensac/merge-queue/internal/status"
	"github.com/kensac/merge-queue/internal/store"
)

// Context is everything one run works with.
type Context struct {
	Config *config.Config
	Repo   *Repo
	Store  store.Store
	Git    *gitops.Git
	// CanPushWorkflows: the token pushing batches may change .github/workflows.
	CanPushWorkflows bool
	// PushesTriggerWorkflows: a push or fast-forward by this token starts
	// workflows, so nothing needs dispatching after a landing.
	PushesTriggerWorkflows bool
	// Now is the clock; tests replace it.
	Now func() time.Time
}

func (c *Context) now() string {
	clock := c.Now
	if clock == nil {
		clock = time.Now
	}
	return clock().UTC().Format("2006-01-02T15:04:05+00:00")
}

// Reconcile is one run.
func Reconcile(ctx context.Context, run *Context) (*Plan, error) {
	c, repo := run.Config, run.Repo
	plan := repo.Plan
	ordering, err := policy.GetOrdering(c.Ordering)
	if err != nil {
		return plan, err
	}
	formation, err := policy.GetFormation(c.Formation)
	if err != nil {
		return plan, err
	}
	if err := repo.EnsureLabels(ctx); err != nil {
		return plan, err
	}
	state, version, err := run.Store.Load(ctx)
	if err != nil {
		return plan, err
	}
	required, err := repo.Required(ctx)
	if err != nil {
		return plan, err
	}
	plan.Required = checks.Names(required)
	slog.Info("required checks", "base", c.Base, "checks", plan.Required)

	mentioned := state.Numbers()
	for _, batch := range state.Batches {
		mentioned = append(mentioned, batch.PRs...)
	}
	prs, err := repo.PullRequests(ctx, mentioned, required)
	if err != nil {
		return plan, err
	}
	main, err := repo.Ref(ctx, c.Base)
	if err != nil {
		return plan, err
	}
	reports := map[int]model.CheckReport{}
	for _, batch := range state.Batches {
		if reports[batch.ID], err = repo.Report(ctx, batch.Head, required); err != nil {
			return plan, err
		}
	}
	landed := map[int]bool{}
	if len(state.Batches) > 0 && main != state.Batches[0].Base {
		first := state.Batches[0]
		contains := main == first.Head
		if !contains {
			if contains, err = repo.Contains(ctx, first.Head, main); err != nil {
				return plan, err
			}
		}
		if contains {
			landed[first.ID] = true
		}
	}
	observation := &engine.Observation{PRs: prs, Main: main, Reports: reports, Landed: landed}
	timestamp := run.now()

	effects := engine.Sync(state, observation, c, timestamp)
	effects = append(effects, engine.Advance(state, observation, func(batch *model.Batch) bool {
		return repo.Land(ctx, batch)
	})...)
	effects = append(effects, engine.Preempt(state, observation, c, ordering)...)

	capacity, reason, err := repo.Capacity(ctx)
	if err != nil {
		return plan, err
	}
	plan.Capacity, plan.CapacityReason = capacity, reason
	slog.Info("capacity", "batches", capacity, "reason", reason)
	var formed []string
	for {
		spec := engine.NextBatch(state, observation, c, capacity, ordering, formation)
		if spec == nil {
			break
		}
		id, branch := engine.Allocate(state, c)
		candidates := make([]gitops.Candidate, len(spec.PRs))
		for i, number := range spec.PRs {
			pr := prs[number]
			candidates[i] = gitops.Candidate{Number: number, Head: pr.Head, Title: pr.Title, Body: pr.Body}
		}
		slog.Info("building batch", "batch", id, "base", engine.Short(spec.Base), "prs", engine.Refs(spec.PRs))
		result, err := gitops.Build(run.Git, spec.Base, candidates, run.CanPushWorkflows)
		if err == nil && len(result.Order) > 0 {
			err = repo.Push(run.Git, result.Head, branch)
		}
		if err != nil {
			// The entries stay queued and the next run tries again; what this
			// run already decided is still performed and saved below.
			slog.Error("could not build or push a batch", "batch", id, "error", err)
			plan.Errors = append(plan.Errors, fmt.Sprintf("batch %d: %v", id, err))
			break
		}
		effects = append(effects, engine.RecordBuild(state, id, branch, spec.Base, result, timestamp)...)
		if len(result.Order) > 0 {
			formed = append(formed, fmt.Sprintf("formed batch %d on %s as %s: %s",
				id, engine.Short(spec.Base), engine.Short(result.Head), engine.Refs(result.Order)))
		}
	}

	for _, batch := range state.Batches {
		if _, err := repo.EnsurePullRequest(ctx, batch); err != nil {
			return plan, err
		}
	}
	// GitHub's auto-merge would merge a queued pull request on its own the
	// moment it is mergeable, racing the batch it is in. The queue owns it now.
	for _, number := range state.Numbers() {
		if prs[number].AutoMerge {
			if err := repo.DisableAutoMerge(ctx, prs[number]); err != nil {
				return plan, err
			}
		}
	}
	if err := perform(ctx, run, effects, prs); err != nil {
		return plan, err
	}
	if err := publishViews(ctx, run, state, observation, ordering); err != nil {
		return plan, err
	}
	owned := map[string]bool{}
	for _, batch := range state.Batches {
		owned[batch.Branch] = true
	}
	branches, err := repo.BatchBranches(ctx)
	if err != nil {
		return plan, err
	}
	for _, branch := range branches {
		if !owned[branch] {
			if err := repo.DeleteBranch(ctx, branch); err != nil {
				return plan, err
			}
		}
	}

	for _, effect := range effects {
		plan.Effects = append(plan.Effects, engine.Describe(effect))
	}
	plan.Effects = append(plan.Effects, formed...)
	summary := "no change"
	if len(plan.Effects) > 0 {
		summary = strings.Join(plan.Effects, "; ")
	}
	if repo.DryRun {
		slog.Info("[dry run] state not saved")
		return plan, nil
	}
	_, err = run.Store.Save(ctx, state, version, truncate("merge queue: "+summary, 200))
	return plan, err
}

func queueLabelsOn(c *config.Config, pr *model.PullRequest) []string {
	var labels []string
	for _, label := range c.Labels() {
		if pr.Labels[label] {
			labels = append(labels, label)
		}
	}
	return labels
}

func perform(ctx context.Context, run *Context, effects []engine.Effect, prs map[int]*model.PullRequest) error {
	repo, c := run.Repo, run.Config
	landedAny := false
	for _, effect := range effects {
		switch e := effect.(type) {
		case engine.Dequeued:
			if _, err := repo.Comment(ctx, e.PR, e.CommentID, status.Removed(e)); err != nil {
				return err
			}
			if pr := prs[e.PR]; e.RemoveLabels && pr != nil {
				if err := repo.RemoveLabels(ctx, e.PR, queueLabelsOn(c, pr)); err != nil {
					return err
				}
			}
			if err := repo.CommitStatus(ctx, e.Head, "failure", "Removed: "+string(e.Reason), ""); err != nil {
				return err
			}
		case engine.BatchDropped:
			slog.Info("dropping batch", "batch", e.Batch.ID, "why", e.Why)
			if err := repo.DeleteBranch(ctx, e.Batch.Branch); err != nil {
				return err
			}
		case engine.Landed:
			landedAny = true
			if err := performLanded(ctx, run, e, prs); err != nil {
				return err
			}
		}
	}
	if landedAny && !run.PushesTriggerWorkflows {
		return repo.DispatchAfterLand(ctx)
	}
	return nil
}

func performLanded(ctx context.Context, run *Context, e engine.Landed, prs map[int]*model.PullRequest) error {
	repo, c := run.Repo, run.Config
	for _, number := range e.Batch.PRs {
		pr := prs[number]
		if _, err := repo.Comment(ctx, number, e.CommentIDs[number], status.Landed(e, number, repo.API.Repository)); err != nil {
			return err
		}
		if err := repo.CommitStatus(ctx, e.Heads[number], "success", fmt.Sprintf("Landed in batch %d", e.Batch.ID), ""); err != nil {
			return err
		}
		if pr != nil {
			if err := repo.RemoveLabels(ctx, number, queueLabelsOn(c, pr)); err != nil {
				return err
			}
		}
		if err := repo.Close(ctx, number); err != nil {
			return err
		}
		if pr == nil || !c.DeleteHeadBranch || pr.HeadRepo != repo.API.Repository || pr.HeadRef == c.Base {
			continue
		}
		// Deleting a branch another open pull request targets closes that
		// pull request.
		dependents, err := repo.HasDependents(ctx, pr.HeadRef)
		if err != nil {
			return err
		}
		if !dependents {
			if err := repo.DeleteBranch(ctx, pr.HeadRef); err != nil {
				return err
			}
		}
	}
	return repo.DeleteBranch(ctx, e.Batch.Branch)
}

func publishViews(ctx context.Context, run *Context, state *model.State, observation *engine.Observation,
	ordering policy.Ordering,
) error {
	views := engine.Views(state, observation, ordering)
	for _, number := range state.Numbers() {
		view, ok := views[number]
		if !ok {
			continue
		}
		entry := state.Entries[number]
		body := statusBody(run, view, observation)
		sum := sha256.Sum256([]byte(body))
		digest := hex.EncodeToString(sum[:])[:16]
		if digest == entry.StatusDigest {
			continue
		}
		id, err := run.Repo.Comment(ctx, number, entry.CommentID, body)
		if err != nil {
			return err
		}
		entry.CommentID = id
		if err := run.Repo.CommitStatus(ctx, entry.Head, "pending", view.Summary, ""); err != nil {
			return err
		}
		entry.StatusDigest = digest
	}
	return nil
}

// RefreshStatus rewrites one pull request's status comment from the saved
// state and what GitHub reports now, without reconciling. False if it is not
// queued.
//
// It reads the state and never writes it, so it runs outside the queue's
// concurrency group and is never superseded there. The next reconcile still
// compares against the digest it saved last and rewrites the comment
// whenever what it finds differs from that.
func RefreshStatus(ctx context.Context, run *Context, number int) (bool, error) {
	repo := run.Repo
	state, _, err := run.Store.Load(ctx)
	if err != nil {
		return false, err
	}
	entry := state.Entries[number]
	if entry == nil {
		return false, nil
	}
	required, err := repo.Required(ctx)
	if err != nil {
		return false, err
	}
	prs, err := repo.PullRequests(ctx, []int{number}, required)
	if err != nil {
		return false, err
	}
	observation := &engine.Observation{PRs: prs, Reports: map[int]model.CheckReport{}}
	if batch := state.BatchOf(number); batch != nil {
		if observation.Reports[batch.ID], err = repo.Report(ctx, batch.Head, required); err != nil {
			return false, err
		}
	}
	ordering, err := policy.GetOrdering(run.Config.Ordering)
	if err != nil {
		return false, err
	}
	view, ok := engine.ViewOf(state, observation, ordering, number)
	if !ok {
		return false, nil
	}
	if _, err := repo.Comment(ctx, number, entry.CommentID, statusBody(run, view, observation)); err != nil {
		return false, err
	}
	return true, repo.CommitStatus(ctx, entry.Head, "pending", view.Summary, "")
}

func statusBody(run *Context, view engine.View, observation *engine.Observation) string {
	link := ""
	if view.Batch != nil {
		if report, ok := observation.Reports[view.Batch.ID]; ok {
			link = firstURL(report)
		}
	}
	return status.Queued(view, run.Repo.API.Repository, link, run.Config.Label)
}

// firstURL is the link of the first required check that has one. Required
// checks are sorted by name, so this is the alphabetically first.
func firstURL(report model.CheckReport) string {
	names := slices.Sorted(maps.Keys(report.URLs))
	if len(names) == 0 {
		return ""
	}
	return report.URLs[names[0]]
}

// truncate keeps the first n characters of text.
func truncate(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n])
}
