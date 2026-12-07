package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/internal/checks"
	"github.com/kensac/merge-queue/internal/config"
	"github.com/kensac/merge-queue/internal/engine"
	"github.com/kensac/merge-queue/internal/github"
	"github.com/kensac/merge-queue/internal/gitops"
	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/status"
)

// page is the GraphQL API's maximum page size.
const page = 100

// errStop ends a pagination early once it has found what it looked for.
var errStop = errors.New("stop")

// Plan is what a run decided, for the log and the job summary.
type Plan struct {
	Required       []string
	Capacity       int
	CapacityReason string
	Effects        []string
	Writes         []string
	Errors         []string
	// Waiting is batch branches still waiting for someone to open their pull
	// request.
	Waiting []string
}

// Repo is the GitHub reads and writes the queue needs, for one repository.
type Repo struct {
	API    *github.Client
	PRAPI  *github.Client
	Config *config.Config
	DryRun bool
	Plan   *Plan
	// CanOpenPullRequests: batch pull requests can be opened with a token
	// whose events start workflows (MERGE_QUEUE_TOKEN, or a person's token
	// locally).
	CanOpenPullRequests bool
	// MayLand: this run may move the base. Only on Actions, with the workflow
	// token: it cannot bypass branch protection, so protection judges every
	// landing. A person's token may be an admin's.
	MayLand bool
	// AssumeLabelled (dry run only): pull requests observed as if they
	// carried the queue label.
	AssumeLabelled map[int]bool
}

// NewRepo is a Repo with an empty plan.
func NewRepo(api, prAPI *github.Client, c *config.Config, dryRun bool) *Repo {
	return &Repo{API: api, PRAPI: prAPI, Config: c, DryRun: dryRun, Plan: &Plan{}}
}

// Write makes a write, or only logs it in a dry run.
func (r *Repo) Write(description string, action func() error) error {
	r.Plan.Writes = append(r.Plan.Writes, description)
	if r.DryRun {
		slog.Info("[dry run] would " + description)
		return nil
	}
	slog.Info(description)
	return action()
}

// required checks -------------------------------------------------------

// Sources are the APIs required checks are read from.
func (r *Repo) Sources(ctx context.Context) map[string]checks.Source {
	quoted := func(branch string) string { return github.Quote(branch) }
	return map[string]checks.Source{
		"protection": func(branch string) ([]checks.Required, bool, error) {
			var payload checks.ProtectionChecks
			err := r.API.Get(ctx, r.API.Repo("/branches/"+quoted(branch)+"/protection/required_status_checks"), &payload)
			if status := github.StatusOf(err); status == 403 || status == 404 {
				return nil, false, nil
			}
			if err != nil {
				return nil, false, err
			}
			return checks.FromProtection(payload), true, nil
		},
		"branch": func(branch string) ([]checks.Required, bool, error) {
			var payload struct {
				Protection *struct {
					RequiredStatusChecks *checks.ProtectionChecks `json:"required_status_checks"`
				} `json:"protection"`
			}
			if err := r.API.Get(ctx, r.API.Repo("/branches/"+quoted(branch)), &payload); err != nil {
				return nil, false, err
			}
			if payload.Protection == nil || payload.Protection.RequiredStatusChecks == nil {
				return nil, false, nil
			}
			return checks.FromProtection(*payload.Protection.RequiredStatusChecks), true, nil
		},
		"rulesets": func(branch string) ([]checks.Required, bool, error) {
			var rules []checks.Rule
			err := r.API.Get(ctx, r.API.Repo("/rules/branches/"+quoted(branch)), &rules)
			if status := github.StatusOf(err); status == 403 || status == 404 {
				return nil, false, nil
			}
			if err != nil {
				return nil, false, err
			}
			return checks.FromRules(rules), true, nil
		},
	}
}

// Required is the base branch's required checks.
func (r *Repo) Required(ctx context.Context) ([]checks.Required, error) {
	return checks.Discover(r.Config.Base, r.Config.CheckSources, r.Sources(ctx), r.Config.FallbackChecks)
}

// reads -----------------------------------------------------------------

// Ref is the commit a branch points at.
func (r *Repo) Ref(ctx context.Context, branch string) (string, error) {
	var payload struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := r.API.Get(ctx, r.API.Repo("/git/ref/heads/"+github.Quote(branch)), &payload)
	return payload.Object.SHA, err
}

// Contains reports whether descendant contains ancestor.
func (r *Repo) Contains(ctx context.Context, ancestor, descendant string) (bool, error) {
	var payload struct {
		Status string `json:"status"`
	}
	err := r.API.Get(ctx, r.API.Repo(fmt.Sprintf("/compare/%s...%s", ancestor, descendant)), &payload)
	if github.StatusOf(err) == 404 { // a commit GitHub no longer has
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return payload.Status == "identical" || payload.Status == "ahead", nil
}

type checkRun struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	DetailsURL  string `json:"details_url"`
	HTMLURL     string `json:"html_url"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at"`
	App         *struct {
		ID int64 `json:"id"`
	} `json:"app"`
}

// Contexts is every check run and commit status on a commit.
func (r *Repo) Contexts(ctx context.Context, sha string) ([]checks.Context, error) {
	var found []checks.Context
	err := github.Paginate(ctx, r.API, r.API.Repo("/commits/"+sha+"/check-runs"), "check_runs",
		func(run checkRun) error {
			context := checks.Context{
				Name:  run.Name,
				State: checks.CheckRunState(run.Status, run.Conclusion),
				URL:   first(run.DetailsURL, run.HTMLURL),
				Order: checks.Order{Time: first(run.CompletedAt, run.StartedAt), ID: run.ID},
				RunID: run.ID,
			}
			if run.App != nil {
				context.AppID = run.App.ID
			}
			found = append(found, context)
			return nil
		})
	if err != nil {
		return nil, err
	}
	var combined struct {
		Statuses []struct {
			ID        int64  `json:"id"`
			Context   string `json:"context"`
			State     string `json:"state"`
			TargetURL string `json:"target_url"`
			UpdatedAt string `json:"updated_at"`
		} `json:"statuses"`
	}
	if err := r.API.Get(ctx, r.API.Repo("/commits/"+sha+"/status"), &combined); err != nil {
		return nil, err
	}
	for _, item := range combined.Statuses {
		found = append(found, checks.Context{
			Name:  item.Context,
			State: checks.StatusState(item.State),
			URL:   item.TargetURL,
			Order: checks.Order{Time: item.UpdatedAt, ID: item.ID},
		})
	}
	return found, nil
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// Report is the verdict of the required checks on a commit.
func (r *Repo) Report(ctx context.Context, sha string, required []checks.Required) (model.CheckReport, error) {
	contexts, err := r.Contexts(ctx, sha)
	if err != nil {
		return model.CheckReport{}, err
	}
	return checks.Evaluate(contexts, required)
}

const prFields = `
fragment pr on PullRequest {
  id number state isDraft baseRefName headRefName headRefOid title body url
  autoMergeRequest { enabledAt }
  author { login }
  headRepository { nameWithOwner }
  labels(first: 100) { nodes { name } }
  commits(last: 1) { nodes { commit { oid statusCheckRollup { contexts(first: 100) {
    pageInfo { hasNextPage }
    nodes {
      __typename
      ... on CheckRun { name status conclusion detailsUrl startedAt completedAt databaseId
                        checkSuite { app { databaseId } } }
      ... on StatusContext { context state targetUrl createdAt }
    }
  } } } } }
}
`

type prNode struct {
	ID               string `json:"id"`
	Number           int    `json:"number"`
	State            string `json:"state"`
	IsDraft          bool   `json:"isDraft"`
	BaseRefName      string `json:"baseRefName"`
	HeadRefName      string `json:"headRefName"`
	HeadRefOid       string `json:"headRefOid"`
	Title            string `json:"title"`
	Body             string `json:"body"`
	URL              string `json:"url"`
	AutoMergeRequest *struct {
		EnabledAt string `json:"enabledAt"`
	} `json:"autoMergeRequest"`
	Author *struct {
		Login string `json:"login"`
	} `json:"author"`
	HeadRepository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"headRepository"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				Oid               string `json:"oid"`
				StatusCheckRollup *struct {
					Contexts struct {
						PageInfo struct {
							HasNextPage bool `json:"hasNextPage"`
						} `json:"pageInfo"`
						Nodes []rollupNode `json:"nodes"`
					} `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

type rollupNode struct {
	Typename    string `json:"__typename"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	DetailsURL  string `json:"detailsUrl"`
	StartedAt   string `json:"startedAt"`
	CompletedAt string `json:"completedAt"`
	DatabaseID  int64  `json:"databaseId"`
	CheckSuite  *struct {
		App *struct {
			DatabaseID int64 `json:"databaseId"`
		} `json:"app"`
	} `json:"checkSuite"`
	Context   string `json:"context"`
	State     string `json:"state"`
	TargetURL string `json:"targetUrl"`
	CreatedAt string `json:"createdAt"`
}

func (n rollupNode) context() checks.Context {
	if n.Typename == "CheckRun" {
		context := checks.Context{
			Name:  n.Name,
			State: checks.CheckRunState(n.Status, n.Conclusion),
			URL:   n.DetailsURL,
			Order: checks.Order{Time: first(n.CompletedAt, n.StartedAt), ID: n.DatabaseID},
			RunID: n.DatabaseID,
		}
		if n.CheckSuite != nil && n.CheckSuite.App != nil {
			context.AppID = n.CheckSuite.App.DatabaseID
		}
		return context
	}
	return checks.Context{
		Name:  n.Context,
		State: checks.StatusState(n.State),
		URL:   n.TargetURL,
		Order: checks.Order{Time: n.CreatedAt},
	}
}

// PullRequests is every open pull request carrying a queue label, plus the
// numbers asked for whatever their state.
func (r *Repo) PullRequests(ctx context.Context, numbers []int, required []checks.Required) (map[int]*model.PullRequest, error) {
	owner, name, _ := strings.Cut(r.API.Repository, "/")
	var nodes []prNode
	var cursor *string
	for {
		var data struct {
			Repository struct {
				PullRequests struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []prNode `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		}
		err := r.API.GraphQL(ctx,
			"query($owner: String!, $name: String!, $labels: [String!], $cursor: String) {"+
				" repository(owner: $owner, name: $name) {"+
				fmt.Sprintf(" pullRequests(states: OPEN, labels: $labels, first: %d, after: $cursor) {", page)+
				" pageInfo { hasNextPage endCursor } nodes { ...pr } } } }"+prFields,
			map[string]any{"owner": owner, "name": name, "labels": r.Config.Labels(), "cursor": cursor},
			&data)
		if err != nil {
			return nil, err
		}
		connection := data.Repository.PullRequests
		nodes = append(nodes, connection.Nodes...)
		if !connection.PageInfo.HasNextPage {
			break
		}
		end := connection.PageInfo.EndCursor
		cursor = &end
	}
	seen := map[int]bool{}
	for _, node := range nodes {
		seen[node.Number] = true
	}
	var missing []int
	for _, number := range numbers {
		if !seen[number] {
			missing = append(missing, number)
			seen[number] = true
		}
	}
	for number := range r.AssumeLabelled {
		if !seen[number] {
			missing = append(missing, number)
			seen[number] = true
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		aliases := make([]string, len(missing))
		for i, number := range missing {
			aliases[i] = fmt.Sprintf("p%d: pullRequest(number: %d) { ...pr }", number, number)
		}
		var data struct {
			Repository map[string]*prNode `json:"repository"`
		}
		err := r.API.GraphQL(ctx,
			"query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) { "+
				strings.Join(aliases, " ")+" } }"+prFields,
			map[string]any{"owner": owner, "name": name}, &data)
		if err != nil {
			return nil, err
		}
		for _, number := range missing {
			if node := data.Repository[fmt.Sprintf("p%d", number)]; node != nil {
				nodes = append(nodes, *node)
			}
		}
	}
	out := make(map[int]*model.PullRequest, len(nodes))
	for _, node := range nodes {
		pr, err := r.pullRequest(ctx, node, required)
		if err != nil {
			return nil, err
		}
		if r.AssumeLabelled[pr.Number] {
			pr.Labels[r.Config.Label] = true
		}
		out[pr.Number] = pr
	}
	return out, nil
}

func (r *Repo) pullRequest(ctx context.Context, node prNode, required []checks.Required) (*model.PullRequest, error) {
	var contexts []checks.Context
	var rollupOK bool
	if len(node.Commits.Nodes) > 0 {
		commit := node.Commits.Nodes[0].Commit
		rollup := commit.StatusCheckRollup
		if rollup != nil && !rollup.Contexts.PageInfo.HasNextPage && commit.Oid == node.HeadRefOid {
			rollupOK = true
			for _, item := range rollup.Contexts.Nodes {
				contexts = append(contexts, item.context())
			}
		}
	}
	if !rollupOK {
		var err error
		if contexts, err = r.Contexts(ctx, node.HeadRefOid); err != nil {
			return nil, err
		}
	}
	report, err := checks.Evaluate(contexts, required)
	if err != nil {
		return nil, err
	}
	labels := map[string]bool{}
	for _, label := range node.Labels.Nodes {
		labels[label.Name] = true
	}
	pr := &model.PullRequest{
		Number:    node.Number,
		Head:      node.HeadRefOid,
		State:     node.State,
		Draft:     node.IsDraft,
		Base:      node.BaseRefName,
		Labels:    labels,
		Title:     node.Title,
		Body:      node.Body,
		HeadRef:   node.HeadRefName,
		Checks:    report,
		URL:       node.URL,
		NodeID:    node.ID,
		AutoMerge: node.AutoMergeRequest != nil,
	}
	if node.Author != nil {
		pr.Author = node.Author.Login
	}
	if node.HeadRepository != nil {
		pr.HeadRepo = node.HeadRepository.NameWithOwner
	}
	return pr, nil
}

// Capacity is how many batches to test at once: runner slots over the jobs
// one batch's checks take.
func (r *Repo) Capacity(ctx context.Context) (int, string, error) {
	c := r.Config
	if c.ConcurrentBatches > 0 {
		return c.ConcurrentBatches, "set in .github/merge-queue.toml", nil
	}
	jobs := 0
	var parts []string
	for _, workflow := range c.CheckWorkflows {
		var runs struct {
			WorkflowRuns []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		err := r.API.Get(ctx, r.API.Repo(fmt.Sprintf("/actions/workflows/%s/runs?branch=%s&status=success&per_page=1",
			github.Quote(workflow), url.QueryEscape(c.Base))), &runs)
		if err != nil {
			return 0, "", err
		}
		if len(runs.WorkflowRuns) == 0 {
			// No successful run to measure: count it as one job, the least it can be.
			jobs++
			parts = append(parts, workflow+": unmeasured, counted as 1 job")
			continue
		}
		id := runs.WorkflowRuns[0].ID
		count := 0
		err = github.Paginate(ctx, r.API, r.API.Repo(fmt.Sprintf("/actions/runs/%d/jobs", id)), "jobs",
			func(job struct {
				Conclusion string `json:"conclusion"`
			},
			) error {
				if job.Conclusion != "skipped" {
					count++
				}
				return nil
			})
		if err != nil {
			return 0, "", err
		}
		jobs += count
		parts = append(parts, fmt.Sprintf("%s: %d jobs in run %d", workflow, count, id))
	}
	batches := max(1, c.RunnerConcurrency/max(jobs, 1))
	reason := fmt.Sprintf("%d concurrent runner jobs / %d jobs per batch (%s)",
		c.RunnerConcurrency, jobs, strings.Join(parts, "; "))
	return batches, reason, nil
}

// writes ----------------------------------------------------------------

// Push pushes a batch's head to its branch.
func (r *Repo) Push(git *gitops.Git, sha, branch string) error {
	return r.Write(fmt.Sprintf("push %s to %s", engine.Short(sha), branch), func() error {
		return git.Push(sha, branch)
	})
}

// DeleteBranch deletes a branch; one already gone is fine.
func (r *Repo) DeleteBranch(ctx context.Context, branch string) error {
	return r.Write("delete branch "+branch, func() error {
		err := r.API.Delete(ctx, r.API.Repo("/git/refs/heads/"+github.Quote(branch)))
		if status := github.StatusOf(err); status == 404 || status == 422 {
			return nil
		}
		return err
	})
}

// Land fast-forwards the base branch to the batch head. Protection may refuse.
//
// Always with the workflow token, which cannot bypass protection, so a
// landing happens only when the required checks passed on the batch's pull
// request. Measured 2026-11-29: protection refuses a fast-forward whose
// checks came from dispatched runs, and accepts it once the same commit's
// pull_request checks pass.
func (r *Repo) Land(ctx context.Context, batch *model.Batch) bool {
	description := fmt.Sprintf("fast-forward %s to %s (batch %d)", r.Config.Base, engine.Short(batch.Head), batch.ID)
	if !r.MayLand {
		slog.Info(description + ": left to the run on Actions")
		return false
	}
	if r.DryRun {
		_ = r.Write(description, func() error { return nil })
		return false
	}
	err := r.Write(description, func() error {
		return r.API.Patch(ctx, r.API.Repo("/git/refs/heads/"+github.Quote(r.Config.Base)),
			map[string]any{"sha": batch.Head, "force": false}, nil)
	})
	if err != nil {
		slog.Error("landing was refused", "batch", batch.ID, "error", err)
		return false
	}
	return true
}

type pull struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
}

// PullRequestOf is the open pull request from a batch's branch, or nil.
func (r *Repo) PullRequestOf(ctx context.Context, batch *model.Batch) (*pull, error) {
	var found []pull
	head := url.QueryEscape(r.API.Owner() + ":" + batch.Branch)
	if err := r.API.Get(ctx, r.API.Repo("/pulls?state=open&head="+head+"&per_page=1"), &found); err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, nil
	}
	return &found[0], nil
}

// EnsurePullRequest opens the batch's pull request if it has none, and
// returns its URL, or "".
//
// Branch protection counts required checks only from pull_request runs, and
// a pull request opened with the workflow token starts no run, so it is
// opened with MERGE_QUEUE_TOKEN. Without one the run says so and a person
// opens it (`gh pr create --head <branch>`); everything else, landing
// included, proceeds once it exists.
func (r *Repo) EnsurePullRequest(ctx context.Context, batch *model.Batch) (string, error) {
	existing, err := r.PullRequestOf(ctx, batch)
	if err != nil || existing != nil {
		if existing != nil {
			return existing.HTMLURL, nil
		}
		return "", err
	}
	if !r.CanOpenPullRequests {
		slog.Warn("a batch needs a pull request to start its checks: set MERGE_QUEUE_TOKEN, or open it by hand",
			"batch", batch.ID, "branch", batch.Branch)
		r.Plan.Waiting = append(r.Plan.Waiting, batch.Branch)
		return "", nil
	}
	listed := make([]string, len(batch.PRs))
	for i, number := range batch.PRs {
		listed[i] = fmt.Sprintf("- #%d: `%s`", number, engine.Short(batch.Commits[number]))
	}
	var created pull
	err = r.Write("open the pull request for "+batch.Branch, func() error {
		return r.PRAPI.Post(ctx, r.PRAPI.Repo("/pulls"), map[string]string{
			"title": fmt.Sprintf("Merge queue batch %d", batch.ID),
			"head":  batch.Branch,
			"base":  r.Config.Base,
			"body": "Built by the merge queue (https://github.com/kensac/merge-queue). One commit per pull " +
				"request, landed on " + r.Config.Base + " by fast-forward once the required checks pass here:\n\n" +
				strings.Join(listed, "\n") + "\n",
		}, &created)
	})
	return created.HTMLURL, err
}

// DispatchAfterLand starts the workflows that must run on the base after a
// landing, since a fast-forward by the workflow token starts none.
func (r *Repo) DispatchAfterLand(ctx context.Context) error {
	for _, workflow := range r.Config.AfterLandWorkflows {
		err := r.Write(fmt.Sprintf("dispatch %s on %s", workflow, r.Config.Base), func() error {
			return r.API.Post(ctx, r.API.Repo("/actions/workflows/"+github.Quote(workflow)+"/dispatches"),
				map[string]string{"ref": r.Config.Base}, nil)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// HasDependents reports whether an open pull request targets the branch (a
// stacked one).
func (r *Repo) HasDependents(ctx context.Context, branch string) (bool, error) {
	var found []pull
	err := r.API.Get(ctx, r.API.Repo("/pulls?state=open&base="+url.QueryEscape(branch)+"&per_page=1"), &found)
	return len(found) > 0, err
}

// BatchBranches is every branch named like a batch.
func (r *Repo) BatchBranches(ctx context.Context) ([]string, error) {
	var branches []string
	err := github.Paginate(ctx, r.API, r.API.Repo("/git/matching-refs/heads/"+r.Config.BatchBranchPrefix), "",
		func(ref struct {
			Ref string `json:"ref"`
		},
		) error {
			branches = append(branches, strings.TrimPrefix(ref.Ref, "refs/heads/"))
			return nil
		})
	return branches, err
}

// Comment writes the status comment on a pull request, editing the one it
// already has, and returns its id.
func (r *Repo) Comment(ctx context.Context, number int, commentID *int64, body string) (*int64, error) {
	if commentID == nil {
		found, err := r.findComment(ctx, number)
		if err != nil {
			return nil, err
		}
		commentID = found
	}
	if commentID != nil {
		id := *commentID
		err := r.Write(fmt.Sprintf("edit status comment on #%d", number), func() error {
			return r.API.Patch(ctx, r.API.Repo(fmt.Sprintf("/issues/comments/%d", id)), map[string]string{"body": body}, nil)
		})
		return commentID, err
	}
	var created struct {
		ID int64 `json:"id"`
	}
	err := r.Write(fmt.Sprintf("comment status on #%d", number), func() error {
		return r.API.Post(ctx, r.API.Repo(fmt.Sprintf("/issues/%d/comments", number)), map[string]string{"body": body}, &created)
	})
	if err != nil || created.ID == 0 {
		return nil, err
	}
	return &created.ID, nil
}

func (r *Repo) findComment(ctx context.Context, number int) (*int64, error) {
	var found *int64
	err := github.Paginate(ctx, r.API, r.API.Repo(fmt.Sprintf("/issues/%d/comments", number)), "",
		func(item struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
		},
		) error {
			if strings.Contains(item.Body, status.Marker) {
				id := item.ID
				found = &id
				return errStop
			}
			return nil
		})
	if err != nil && !errors.Is(err, errStop) {
		return nil, err
	}
	return found, nil
}

// CommitStatus sets the merge-queue commit status on a pull request's head.
func (r *Repo) CommitStatus(ctx context.Context, sha, state, description, target string) error {
	if sha == "" {
		return nil
	}
	body := map[string]string{"state": state, "context": "merge-queue", "description": status.Short(description)}
	if target != "" {
		body["target_url"] = target
	}
	return r.Write(fmt.Sprintf("set merge-queue status %s on %s", state, engine.Short(sha)), func() error {
		return r.API.Post(ctx, r.API.Repo("/statuses/"+sha), body, nil)
	})
}

// RemoveLabels removes labels from a pull request; one already gone is fine.
func (r *Repo) RemoveLabels(ctx context.Context, number int, labels []string) error {
	labels = slices.Sorted(slices.Values(labels))
	for _, label := range labels {
		err := r.Write(fmt.Sprintf("remove label %s from #%d", label, number), func() error {
			err := r.API.Delete(ctx, r.API.Repo(fmt.Sprintf("/issues/%d/labels/%s", number, github.Quote(label))))
			if github.StatusOf(err) == 404 {
				return nil
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// AddLabels adds labels to a pull request.
func (r *Repo) AddLabels(ctx context.Context, number int, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	return r.Write(fmt.Sprintf("add labels %s to #%d", strings.Join(labels, ", "), number), func() error {
		return r.API.Post(ctx, r.API.Repo(fmt.Sprintf("/issues/%d/labels", number)), map[string]any{"labels": labels}, nil)
	})
}

// DisableAutoMerge turns off GitHub's auto-merge on a queued pull request.
func (r *Repo) DisableAutoMerge(ctx context.Context, pr *model.PullRequest) error {
	return r.Write(fmt.Sprintf("turn off auto-merge on #%d", pr.Number), func() error {
		return r.API.GraphQL(ctx,
			"mutation($id: ID!) { disablePullRequestAutoMerge(input: {pullRequestId: $id}) { clientMutationId } }",
			map[string]any{"id": pr.NodeID}, nil)
	})
}

// Close closes a pull request.
func (r *Repo) Close(ctx context.Context, number int) error {
	return r.Write(fmt.Sprintf("close #%d", number), func() error {
		return r.API.Patch(ctx, r.API.Repo(fmt.Sprintf("/pulls/%d", number)), map[string]string{"state": "closed"}, nil)
	})
}

// EnsureLabels creates the queue's labels if the repository lacks them.
func (r *Repo) EnsureLabels(ctx context.Context) error {
	colours := [][2]string{{r.Config.Label, "0e8a16"}, {r.Config.HotfixLabel, "b60205"}}
	for _, pair := range colours {
		label, colour := pair[0], pair[1]
		err := r.API.Get(ctx, r.API.Repo("/labels/"+github.Quote(label)), nil)
		if err == nil {
			continue
		}
		if github.StatusOf(err) != 404 {
			return err
		}
		err = r.Write("create label "+label, func() error {
			return r.API.Post(ctx, r.API.Repo("/labels"), map[string]string{"name": label, "color": colour}, nil)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
