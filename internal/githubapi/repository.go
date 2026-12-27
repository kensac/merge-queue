package githubapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// graphQLPage is the GraphQL API's largest page.
const graphQLPage = 100

// errFound ends a pagination once it has found what it looked for.
var errFound = errors.New("found")

// doing says what the queue was doing when a request failed; no error stays
// none.
func doing(err error, format string, args ...any) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf(format+": %w", append(args, err)...)
}

// RepositorySettings are the parts of the configuration the adapter reads
// with.
type RepositorySettings struct {
	Base              domain.BranchName
	QueueLabels       []domain.LabelName
	BatchBranchPrefix string
	// RequirementSources are read in order; FallbackRequirements are used
	// when none reports a requirement.
	RequirementSources   []domain.RequirementSource
	FallbackRequirements []domain.CheckName
	// CheckWorkflows produce the required checks; their last successful
	// workflow run on the base measures the jobs one attempt takes.
	CheckWorkflows    []string
	RunnerConcurrency int
	// ConcurrentBatches, when set, is the capacity, unmeasured.
	ConcurrentBatches int
	// AssumeLabelled (dry runs only) reads these pull requests as if they
	// carried the queue label.
	AssumeLabelled map[domain.PullRequestNumber]bool
	// ReadChangedFiles reads each pull request's changed files, which
	// [batching] isolate_paths and [lanes] need: with the pull requests, and
	// in one more request a page for a pull request changing more than one
	// page of files.
	ReadChangedFiles bool
}

// Repository is the GitHub port of internal/executor over the REST and
// GraphQL APIs.
type Repository struct {
	// Client makes every request but one: PullRequestClient opens batch pull
	// requests, with a token whose events start workflows.
	Client            *Client
	PullRequestClient *Client
	Settings          RepositorySettings
}

// RateLimit is the rate limit GitHub last reported to the client making
// every request but one.
func (r *Repository) RateLimit() (remaining, limit int) { return r.Client.RateLimit() }

// Repository implements the port.
func (r *Repository) Repository() string { return r.Client.Repository }

func (r *Repository) path(suffix string) string { return r.Client.Repo(suffix) }

// --- check requirements ------------------------------------------------------

// ProtectionChecks is a `required_status_checks` object from either classic
// protection endpoint.
type ProtectionChecks struct {
	Contexts []string `json:"contexts"`
	Checks   []struct {
		Context string `json:"context"`
		AppID   *int64 `json:"app_id"`
	} `json:"checks"`
}

// RequirementsOfProtection parses a `required_status_checks` object.
func RequirementsOfProtection(payload ProtectionChecks) []domain.CheckRequirement {
	if len(payload.Checks) > 0 {
		out := make([]domain.CheckRequirement, len(payload.Checks))
		for i, item := range payload.Checks {
			out[i] = domain.CheckRequirement{Name: domain.CheckName(item.Context), App: valueOf(item.AppID)}
		}
		return out
	}
	out := make([]domain.CheckRequirement, len(payload.Contexts))
	for i, name := range payload.Contexts {
		out[i] = domain.CheckRequirement{Name: domain.CheckName(name)}
	}
	return out
}

// Rule is one rule from the rules-for-a-branch endpoint.
type Rule struct {
	Type       string `json:"type"`
	Parameters struct {
		RequiredStatusChecks []struct {
			Context       string `json:"context"`
			IntegrationID *int64 `json:"integration_id"`
		} `json:"required_status_checks"`
	} `json:"parameters"`
}

// RequirementsOfRules collects the required status checks of a branch's
// rules.
func RequirementsOfRules(rules []Rule) []domain.CheckRequirement {
	var out []domain.CheckRequirement
	for _, rule := range rules {
		if rule.Type != "required_status_checks" {
			continue
		}
		for _, item := range rule.Parameters.RequiredStatusChecks {
			out = append(out, domain.CheckRequirement{
				Name: domain.CheckName(item.Context), App: valueOf(item.IntegrationID),
			})
		}
	}
	return out
}

func valueOf(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

// hidden reports whether err is GitHub saying this token cannot see what it
// asked for. A rate limit also answers 403, and says nothing about the
// token: it is an error like any other, so the reconcile stops and the next
// asks again.
func hidden(err error) bool {
	switch StatusOf(err) {
	case http.StatusNotFound:
		return true
	case http.StatusForbidden:
		return !RateLimited(err)
	}
	return false
}

// readRequirements reads one source. Readable is false when the token
// cannot see it.
func (r *Repository) readRequirements(ctx context.Context, source domain.RequirementSource) (domain.RequirementReading, error) {
	reading := domain.RequirementReading{Source: source}
	branch := Quote(string(r.Settings.Base))
	switch source {
	case domain.SourceProtection:
		var payload ProtectionChecks
		err := r.Client.Get(ctx, r.path("/branches/"+branch+"/protection/required_status_checks"), &payload)
		if hidden(err) {
			return reading, nil
		}
		if err != nil {
			return reading, err
		}
		reading.Readable, reading.Requirements = true, RequirementsOfProtection(payload)
	case domain.SourceBranch:
		var payload struct {
			Protection *struct {
				RequiredStatusChecks *ProtectionChecks `json:"required_status_checks"`
			} `json:"protection"`
		}
		if err := r.Client.Get(ctx, r.path("/branches/"+branch), &payload); err != nil {
			return reading, err
		}
		if payload.Protection == nil || payload.Protection.RequiredStatusChecks == nil {
			return reading, nil
		}
		reading.Readable = true
		reading.Requirements = RequirementsOfProtection(*payload.Protection.RequiredStatusChecks)
	case domain.SourceRulesets:
		var rules []Rule
		err := r.Client.Get(ctx, r.path("/rules/branches/"+branch), &rules)
		if hidden(err) {
			return reading, nil
		}
		if err != nil {
			return reading, err
		}
		reading.Readable, reading.Requirements = true, RequirementsOfRules(rules)
	default:
		return reading, fmt.Errorf("unknown check requirement source %q", source)
	}
	return reading, nil
}

// CheckRequirements implements the port: the union of what every readable
// source reports, or the fallback.
func (r *Repository) CheckRequirements(ctx context.Context) ([]domain.CheckRequirement, error) {
	var readings []domain.RequirementReading
	for _, source := range r.Settings.RequirementSources {
		if domain.SkipsSource(source, readings) {
			continue
		}
		reading, err := r.readRequirements(ctx, source)
		if err != nil {
			return nil, fmt.Errorf("reading check requirements from %s: %w", source, err)
		}
		if !reading.Readable {
			slog.Info("check requirement source not readable with this token", "source", source)
		} else {
			slog.Info("check requirement source read", "source", source,
				"requirements", domain.RequirementNames(reading.Requirements))
		}
		readings = append(readings, reading)
	}
	requirements, err := domain.CombineRequirements(readings, r.Settings.FallbackRequirements)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.Settings.Base, err)
	}
	return requirements, nil
}

// --- reads -------------------------------------------------------------------

// BranchHead implements the port.
func (r *Repository) BranchHead(ctx context.Context, branch domain.BranchName) (domain.CommitSHA, error) {
	var payload struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	err := r.Client.Get(ctx, r.path("/git/ref/heads/"+Quote(string(branch))), &payload)
	if err != nil {
		return "", fmt.Errorf("reading the head of %s: %w", branch, err)
	}
	return domain.CommitSHA(payload.Object.SHA), nil
}

// Contains implements the port.
func (r *Repository) Contains(ctx context.Context, ancestor, descendant domain.CommitSHA) (bool, error) {
	var payload struct {
		Status string `json:"status"`
	}
	err := r.Client.Get(ctx, r.path(fmt.Sprintf("/compare/%s...%s", ancestor, descendant)), &payload)
	if StatusOf(err) == http.StatusNotFound { // a commit GitHub no longer has
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("comparing %s with %s: %w", ancestor.Short(), descendant.Short(), err)
	}
	return payload.Status == "identical" || payload.Status == "ahead", nil
}

type checkRunPayload struct {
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

type statusPayload struct {
	ID        int64  `json:"id"`
	Context   string `json:"context"`
	State     string `json:"state"`
	TargetURL string `json:"target_url"`
	UpdatedAt string `json:"updated_at"`
}

// ChecksOn implements the port: every check run and commit status on a
// commit.
func (r *Repository) ChecksOn(ctx context.Context, commit domain.CommitSHA) ([]domain.Check, error) {
	var found []domain.Check
	err := Paginate(ctx, r.Client, r.path("/commits/"+string(commit)+"/check-runs"), "check_runs",
		func(run checkRunPayload) error {
			check := checkOfRun(run.ID, run.Name, run.Status, run.Conclusion, run.StartedAt, run.CompletedAt)
			check.Link = firstOf(run.DetailsURL, run.HTMLURL)
			if run.App != nil {
				check.App = run.App.ID
			}
			found = append(found, check)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("reading the check runs on %s: %w", commit.Short(), err)
	}
	// The combined status is the newest status of each context, a page at a
	// time (30 unless asked for more).
	err = Paginate(ctx, r.Client, r.path("/commits/"+string(commit)+"/status"), "statuses",
		func(status statusPayload) error {
			found = append(found, domain.Check{
				Name:     domain.CheckName(status.Context),
				State:    domain.CheckStateOfStatus(status.State),
				Link:     status.TargetURL,
				Reported: domain.CheckOrder{Time: status.UpdatedAt, ID: status.ID},
			})
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("reading the commit statuses on %s: %w", commit.Short(), err)
	}
	return found, nil
}

// checkOfRun is a check run as REST or GraphQL reports it, without its link
// and app, which the two name differently. It is ordered by when it
// completed, or started while it has not.
func checkOfRun(id int64, name, status, conclusion, startedAt, completedAt string) domain.Check {
	return domain.Check{
		Name:     domain.CheckName(name),
		State:    domain.CheckStateOfRun(status, conclusion),
		Reported: domain.CheckOrder{Time: firstOf(completedAt, startedAt), ID: id},
		CheckRun: domain.CheckRunID(id),
	}
}

func firstOf(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// pullRequestFields is what the queue reads of a pull request. Its changed
// files come with it when $files asks (ReadChangedFiles), a page of them:
// a request a pull request for them would be most of what a reconcile of a
// long queue sends.
const pullRequestFields = `
fragment pr on PullRequest {
  id number state isDraft baseRefName headRefName headRefOid title body url
  autoMergeRequest { enabledAt }
  author { login }
  headRepository { nameWithOwner }
  labels(first: 100) { nodes { name } }
  files(first: 100) @include(if: $files) { pageInfo { hasNextPage } nodes { path } }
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

type pullRequestNode struct {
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
	// Files is nil when they were not asked for, or GitHub has none to give.
	Files *struct {
		PageInfo struct {
			HasNextPage bool `json:"hasNextPage"`
		} `json:"pageInfo"`
		Nodes []struct {
			Path string `json:"path"`
		} `json:"nodes"`
	} `json:"files"`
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

func (n rollupNode) check() domain.Check {
	if n.Typename == "CheckRun" {
		check := checkOfRun(n.DatabaseID, n.Name, n.Status, n.Conclusion, n.StartedAt, n.CompletedAt)
		check.Link = n.DetailsURL
		if n.CheckSuite != nil && n.CheckSuite.App != nil {
			check.App = n.CheckSuite.App.DatabaseID
		}
		return check
	}
	return domain.Check{
		Name:     domain.CheckName(n.Context),
		State:    domain.CheckStateOfStatus(n.State),
		Link:     n.TargetURL,
		Reported: domain.CheckOrder{Time: n.CreatedAt},
	}
}

// PullRequests implements the port.
func (r *Repository) PullRequests(ctx context.Context, numbers []domain.PullRequestNumber,
	requirements []domain.CheckRequirement,
) (map[domain.PullRequestNumber]*domain.PullRequest, error) {
	owner, name, _ := strings.Cut(r.Client.Repository, "/")
	labels := make([]string, len(r.Settings.QueueLabels))
	for i, label := range r.Settings.QueueLabels {
		labels[i] = string(label)
	}
	readFiles := r.Settings.ReadChangedFiles
	var nodes []pullRequestNode
	var cursor *string
	for {
		var data struct {
			Repository struct {
				PullRequests struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []pullRequestNode `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		}
		err := r.Client.GraphQL(ctx,
			"query($owner: String!, $name: String!, $labels: [String!], $cursor: String, $files: Boolean!) {"+
				" repository(owner: $owner, name: $name) {"+
				fmt.Sprintf(" pullRequests(states: OPEN, labels: $labels, first: %d, after: $cursor) {", graphQLPage)+
				" pageInfo { hasNextPage endCursor } nodes { ...pr } } } }"+pullRequestFields,
			map[string]any{"owner": owner, "name": name, "labels": labels, "cursor": cursor, "files": readFiles},
			&data)
		if err != nil {
			return nil, fmt.Errorf("reading the labelled pull requests: %w", err)
		}
		connection := data.Repository.PullRequests
		nodes = append(nodes, connection.Nodes...)
		if !connection.PageInfo.HasNextPage {
			break
		}
		end := connection.PageInfo.EndCursor
		cursor = &end
	}
	seen := map[domain.PullRequestNumber]bool{}
	for _, node := range nodes {
		seen[domain.PullRequestNumber(node.Number)] = true
	}
	var missing []domain.PullRequestNumber
	for _, number := range numbers {
		if !seen[number] {
			missing = append(missing, number)
			seen[number] = true
		}
	}
	for number := range r.Settings.AssumeLabelled {
		if !seen[number] {
			missing = append(missing, number)
			seen[number] = true
		}
	}
	// A pull request stacked on another needs that one, open or not: the
	// queue serves the stack in order, and admits it once that one landed.
	stackedOn, err := r.stackedOn(ctx, nodes)
	if err != nil {
		return nil, err
	}
	for _, number := range stackedOn {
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
			Repository map[string]*pullRequestNode `json:"repository"`
		}
		err := r.Client.GraphQL(ctx,
			"query($owner: String!, $name: String!, $files: Boolean!) { repository(owner: $owner, name: $name) { "+
				strings.Join(aliases, " ")+" } }"+pullRequestFields,
			map[string]any{"owner": owner, "name": name, "files": readFiles}, &data)
		if err != nil {
			return nil, fmt.Errorf("reading pull requests %s: %w", domain.Numbers(missing), err)
		}
		for _, number := range missing {
			if node := data.Repository[fmt.Sprintf("p%d", number)]; node != nil {
				nodes = append(nodes, *node)
			}
		}
	}
	out := make(map[domain.PullRequestNumber]*domain.PullRequest, len(nodes))
	for _, node := range nodes {
		pullRequest, err := r.pullRequest(ctx, node, requirements)
		if err != nil {
			return nil, err
		}
		if r.Settings.AssumeLabelled[pullRequest.Number] && len(r.Settings.QueueLabels) > 0 {
			pullRequest.Labels = append(pullRequest.Labels, r.Settings.QueueLabels[0])
		}
		if readFiles {
			if pullRequest.ChangedFiles, err = r.changedFilesOf(ctx, node); err != nil {
				return nil, err
			}
		}
		out[pullRequest.Number] = pullRequest
	}
	return out, nil
}

func (r *Repository) pullRequest(ctx context.Context, node pullRequestNode,
	requirements []domain.CheckRequirement,
) (*domain.PullRequest, error) {
	var checks []domain.Check
	rollupComplete := false
	if len(node.Commits.Nodes) > 0 {
		commit := node.Commits.Nodes[0].Commit
		rollup := commit.StatusCheckRollup
		if rollup != nil && !rollup.Contexts.PageInfo.HasNextPage && commit.Oid == node.HeadRefOid {
			rollupComplete = true
			for _, item := range rollup.Contexts.Nodes {
				checks = append(checks, item.check())
			}
		}
	}
	if !rollupComplete {
		var err error
		if checks, err = r.ChecksOn(ctx, domain.CommitSHA(node.HeadRefOid)); err != nil {
			return nil, err
		}
	}
	verdict, err := domain.Judge(checks, requirements)
	if err != nil {
		return nil, err
	}
	pullRequest := &domain.PullRequest{
		Number:     domain.PullRequestNumber(node.Number),
		State:      domain.PullRequestState(node.State),
		Draft:      node.IsDraft,
		Head:       domain.CommitSHA(node.HeadRefOid),
		HeadBranch: domain.BranchName(node.HeadRefName),
		BaseBranch: domain.BranchName(node.BaseRefName),
		Title:      node.Title,
		Body:       node.Body,
		Checks:     checks,
		OwnVerdict: verdict,
		NodeID:     node.ID,
		AutoMerge:  node.AutoMergeRequest != nil,
	}
	for _, label := range node.Labels.Nodes {
		pullRequest.Labels = append(pullRequest.Labels, domain.LabelName(label.Name))
	}
	if node.Author != nil {
		pullRequest.Author = node.Author.Login
	}
	if node.HeadRepository != nil {
		pullRequest.HeadRepository = node.HeadRepository.NameWithOwner
	}
	return pullRequest, nil
}

type pullRequestPayload struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
}

// newestOpenPullRequest is the newest open pull request matching a query of
// the pulls endpoint (head=, base=), and whether there is one.
func (r *Repository) newestOpenPullRequest(ctx context.Context, query string) (domain.PullRequestNumber, bool, error) {
	var found []pullRequestPayload
	if err := r.Client.Get(ctx, r.path("/pulls?state=open&"+query+"&per_page=1"), &found); err != nil || len(found) == 0 {
		return 0, false, err
	}
	return domain.PullRequestNumber(found[0].Number), true, nil
}

// OpenPullRequestFrom implements the port.
func (r *Repository) OpenPullRequestFrom(ctx context.Context, branch domain.BranchName) (domain.PullRequestNumber, error) {
	number, _, err := r.newestOpenPullRequest(ctx, "head="+url.QueryEscape(r.Client.Owner()+":"+string(branch)))
	return number, doing(err, "finding the open pull request from %s", branch)
}

// HasOpenPullRequestInto implements the port: a stacked pull request
// targets the branch.
func (r *Repository) HasOpenPullRequestInto(ctx context.Context, branch domain.BranchName) (bool, error) {
	_, found, err := r.newestOpenPullRequest(ctx, "base="+url.QueryEscape(string(branch)))
	return found, doing(err, "finding an open pull request into %s", branch)
}

// stackedOn are the pull requests the labelled ones target the head
// branches of, when they are not among them.
func (r *Repository) stackedOn(ctx context.Context, nodes []pullRequestNode) ([]domain.PullRequestNumber, error) {
	heads := map[string]bool{}
	for _, node := range nodes {
		heads[node.HeadRefName] = true
	}
	var numbers []domain.PullRequestNumber
	for _, node := range nodes {
		if node.BaseRefName == string(r.Settings.Base) || heads[node.BaseRefName] {
			continue
		}
		heads[node.BaseRefName] = true
		var found []pullRequestPayload
		query := "/pulls?state=all&per_page=1&head=" + url.QueryEscape(r.Client.Owner()+":"+node.BaseRefName)
		if err := r.Client.Get(ctx, r.path(query), &found); err != nil {
			return nil, fmt.Errorf("reading the pull request %d is stacked on: %w", node.Number, err)
		}
		for _, pullRequest := range found {
			numbers = append(numbers, domain.PullRequestNumber(pullRequest.Number))
		}
	}
	return numbers, nil
}

// DashboardTitle is the dashboard issue's title.
const DashboardTitle = "Merge queue dashboard"

// WriteDashboard implements the port.
func (r *Repository) WriteDashboard(ctx context.Context, label domain.LabelName, body string) error {
	issue, found, err := r.dashboardIssue(ctx, label)
	if err != nil {
		return err
	}
	if found {
		err := r.Client.Patch(ctx, r.path(fmt.Sprintf("/issues/%d", issue)), map[string]string{"body": body}, nil)
		if err != nil {
			return fmt.Errorf("writing the dashboard issue %s: %w", issue, err)
		}
		return nil
	}
	err = r.Client.Post(ctx, r.path("/issues"), map[string]any{
		"title": DashboardTitle, "body": body, "labels": []string{string(label)},
	}, nil)
	if err != nil {
		return fmt.Errorf("opening the dashboard issue: %w", err)
	}
	return nil
}

// dashboardIssue is the newest open issue that carries the label and whose
// body the queue wrote. Anyone who can triage can put the label on a pull
// request or on another issue, and the label alone would have the queue
// write the dashboard over that one's body: the marker says which is the
// dashboard.
func (r *Repository) dashboardIssue(ctx context.Context, label domain.LabelName) (domain.IssueNumber, bool, error) {
	var issue domain.IssueNumber
	// The issues endpoint lists pull requests too, each with a pull_request
	// key, newest first.
	err := Paginate(ctx, r.Client, r.path("/issues?state=open&labels="+url.QueryEscape(string(label))), "",
		func(item struct {
			Number      int       `json:"number"`
			Body        string    `json:"body"`
			PullRequest *struct{} `json:"pull_request"`
		},
		) error {
			if item.PullRequest != nil || !strings.Contains(item.Body, domain.DashboardMarker) {
				return nil
			}
			issue = domain.IssueNumber(item.Number)
			return errFound
		})
	if errors.Is(err, errFound) {
		return issue, true, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("finding the dashboard issue: %w", err)
	}
	return 0, false, nil
}

// Permission implements the port. GitHub reports maintain as write in
// permission, and the role itself in role_name. Triage it reports as read,
// and an organisation's custom role by its own name, so triage is read from
// what the user may do, which holds for a custom role built on it too.
func (r *Repository) Permission(ctx context.Context, user string) (string, error) {
	var payload struct {
		Permission string `json:"permission"`
		RoleName   string `json:"role_name"`
		User       struct {
			Permissions struct {
				Triage bool `json:"triage"`
			} `json:"permissions"`
		} `json:"user"`
	}
	err := r.Client.Get(ctx, r.path("/collaborators/"+url.PathEscape(user)+"/permission"), &payload)
	if StatusOf(err) == http.StatusNotFound {
		return "none", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading %s's permission: %w", user, err)
	}
	if payload.RoleName == "maintain" {
		return payload.RoleName, nil
	}
	if payload.Permission == "read" && payload.User.Permissions.Triage {
		return "triage", nil
	}
	return payload.Permission, nil
}

// IssueBody implements the port.
func (r *Repository) IssueBody(ctx context.Context, issue domain.PullRequestNumber) (string, error) {
	var payload struct {
		Body string `json:"body"`
	}
	err := r.Client.Get(ctx, r.path(fmt.Sprintf("/issues/%d", issue)), &payload)
	return payload.Body, doing(err, "reading the body of %s", issue)
}

// SetIssueBody implements the port.
func (r *Repository) SetIssueBody(ctx context.Context, issue domain.PullRequestNumber, body string) error {
	err := r.Client.Patch(ctx, r.path(fmt.Sprintf("/issues/%d", issue)), map[string]string{"body": body}, nil)
	return doing(err, "writing the body of %s", issue)
}

// Freezes implements the port.
func (r *Repository) Freezes(ctx context.Context, label domain.LabelName) ([]domain.Freeze, error) {
	var freezes []domain.Freeze
	err := Paginate(ctx, r.Client, r.path("/issues?state=open&labels="+url.QueryEscape(string(label))), "",
		func(issue struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
		},
		) error {
			freezes = append(freezes, domain.Freeze{Issue: domain.IssueNumber(issue.Number), Title: issue.Title})
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("reading what freezes the queue: %w", err)
	}
	return freezes, nil
}

// BatchBranches implements the port.
func (r *Repository) BatchBranches(ctx context.Context) ([]domain.BranchName, error) {
	var branches []domain.BranchName
	err := Paginate(ctx, r.Client, r.path("/git/matching-refs/heads/"+r.Settings.BatchBranchPrefix), "",
		func(ref struct {
			Ref string `json:"ref"`
		},
		) error {
			branches = append(branches, domain.BranchName(strings.TrimPrefix(ref.Ref, "refs/heads/")))
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("listing batch branches: %w", err)
	}
	return branches, nil
}

// MissingLabels implements the port. The first page of the repository's
// labels answers for every label on it, in one request however many labels
// the queue has; only in a repository with more labels than a page is a
// label not on it asked for by name.
func (r *Repository) MissingLabels(ctx context.Context, labels []domain.LabelName) ([]domain.LabelName, error) {
	type listed struct {
		Name domain.LabelName `json:"name"`
	}
	var page []listed
	headers, err := r.Client.Request(ctx, http.MethodGet, r.path(fmt.Sprintf("/labels?per_page=%d", restPage)), nil, &page)
	if err != nil {
		return nil, fmt.Errorf("listing the repository's labels: %w", err)
	}
	more := nextLink(headers.Get("Link")) != ""
	var missing []domain.LabelName
	for _, label := range labels {
		if slices.ContainsFunc(page, func(item listed) bool { return item.Name.Is(label) }) {
			continue
		}
		if !more {
			missing = append(missing, label)
			continue
		}
		err := r.Client.Get(ctx, r.path("/labels/"+Quote(string(label))), nil)
		switch {
		case err == nil:
		case StatusOf(err) == http.StatusNotFound:
			missing = append(missing, label)
		default:
			return nil, fmt.Errorf("reading label %s: %w", label, err)
		}
	}
	return missing, nil
}

// Capacity implements the port: runner slots over the jobs one attempt
// takes, measured from each check workflow's last successful workflow run on
// the base.
func (r *Repository) Capacity(ctx context.Context) (int, string, error) {
	settings := r.Settings
	if settings.ConcurrentBatches > 0 {
		return settings.ConcurrentBatches, "set in .github/merge-queue.toml", nil
	}
	measured := make([]domain.WorkflowJobs, 0, len(settings.CheckWorkflows))
	for _, workflow := range settings.CheckWorkflows {
		var runs struct {
			WorkflowRuns []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		err := r.Client.Get(ctx, r.path(fmt.Sprintf("/actions/workflows/%s/runs?branch=%s&status=success&per_page=1",
			Quote(workflow), url.QueryEscape(string(settings.Base)))), &runs)
		if err != nil {
			return 0, "", fmt.Errorf("measuring %s: %w", workflow, err)
		}
		if len(runs.WorkflowRuns) == 0 {
			// No successful workflow run to measure.
			measured = append(measured, domain.WorkflowJobs{Workflow: workflow})
			continue
		}
		id := runs.WorkflowRuns[0].ID
		count := 0
		err = Paginate(ctx, r.Client, r.path(fmt.Sprintf("/actions/runs/%d/jobs", id)), "jobs",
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
			return 0, "", fmt.Errorf("measuring %s: %w", workflow, err)
		}
		measured = append(measured, domain.WorkflowJobs{Workflow: workflow, WorkflowRun: domain.WorkflowRunID(id), Jobs: count})
	}
	batches, reason := domain.MeasuredCapacity(settings.RunnerConcurrency, measured)
	return batches, reason, nil
}

// --- writes ------------------------------------------------------------------

// CreateLabel implements the port.
func (r *Repository) CreateLabel(ctx context.Context, label domain.LabelName, colour string) error {
	err := r.Client.Post(ctx, r.path("/labels"), map[string]string{"name": string(label), "color": colour}, nil)
	return doing(err, "creating the label %s", label)
}

// FastForward implements the port. Always with the workflow token, which
// cannot bypass protection, so protection judges every landing. Measured
// 2026-11-29: protection refuses a fast-forward whose checks came from
// dispatched workflow runs, and accepts it once the same commit's
// pull_request checks pass.
func (r *Repository) FastForward(ctx context.Context, branch domain.BranchName, commit domain.CommitSHA) error {
	err := r.Client.Patch(ctx, r.path("/git/refs/heads/"+Quote(string(branch))),
		map[string]any{"sha": string(commit), "force": false}, nil)
	return doing(err, "fast-forwarding %s to %s", branch, commit.Short())
}

// DeleteBranch implements the port; a branch already gone is fine.
func (r *Repository) DeleteBranch(ctx context.Context, branch domain.BranchName) error {
	err := r.Client.Delete(ctx, r.path("/git/refs/heads/"+Quote(string(branch))))
	if status := StatusOf(err); status == http.StatusNotFound || status == http.StatusUnprocessableEntity {
		return nil
	}
	return doing(err, "deleting the branch %s", branch)
}

// OpenPullRequest implements the port, with PullRequestClient.
func (r *Repository) OpenPullRequest(ctx context.Context, head, base domain.BranchName, title, body string) error {
	client := r.PullRequestClient
	err := client.Post(ctx, client.Repo("/pulls"), map[string]string{
		"title": title, "head": string(head), "base": string(base), "body": body,
	}, nil)
	return doing(pullRequestTokenError(err), "opening a pull request from %s into %s", head, base)
}

// ErrPullRequestToken is the pull request token being refused: expired,
// revoked, or without access to open pull requests here.
var ErrPullRequestToken = errors.New("the pull-request-token was refused")

// pullRequestTokenError says what to do when GitHub refuses the pull request
// token, which a fine-grained token's expiry makes routine.
func pullRequestTokenError(err error) error {
	switch StatusOf(err) {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: it is expired, revoked or mistyped. Create a new fine-grained token "+
			"for this repository with Pull requests: read and write, and store it in the secret the "+
			"workflow passes as pull-request-token: %w", ErrPullRequestToken, err)
	case http.StatusForbidden, http.StatusNotFound:
		return fmt.Errorf("%w: it cannot open pull requests here. Give the token access to this "+
			"repository with Pull requests: read and write: %w", ErrPullRequestToken, err)
	}
	return err
}

// WriteStatusComment implements the port. A comment that is gone (a person
// deleted it) is not there to edit: the comment carrying the marker is edited
// instead, or a new one created, and its id returned to be recorded.
func (r *Repository) WriteStatusComment(ctx context.Context, entry domain.PullRequestNumber,
	comment *domain.CommentID, body string,
) (domain.CommentID, error) {
	if comment != nil {
		if edited, err := r.editComment(ctx, *comment, body); edited || err != nil {
			return *comment, err
		}
	}
	found, err := r.findStatusComment(ctx, entry)
	if err != nil {
		return 0, err
	}
	if found != nil {
		if edited, err := r.editComment(ctx, *found, body); edited || err != nil {
			return *found, err
		}
	}
	var created struct {
		ID int64 `json:"id"`
	}
	err = r.Client.Post(ctx, r.path(fmt.Sprintf("/issues/%d/comments", entry)), map[string]string{"body": body}, &created)
	return domain.CommentID(created.ID), doing(err, "writing the status comment on %s", entry)
}

// editComment rewrites a comment's body, reporting false if it is gone.
func (r *Repository) editComment(ctx context.Context, comment domain.CommentID, body string) (bool, error) {
	err := r.Client.Patch(ctx, r.path(fmt.Sprintf("/issues/comments/%d", comment)), map[string]string{"body": body}, nil)
	if StatusOf(err) == http.StatusNotFound {
		return false, nil
	}
	return err == nil, doing(err, "editing comment %d", comment)
}

func (r *Repository) findStatusComment(ctx context.Context, entry domain.PullRequestNumber) (*domain.CommentID, error) {
	var found *domain.CommentID
	err := Paginate(ctx, r.Client, r.path(fmt.Sprintf("/issues/%d/comments", entry)), "",
		func(item struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
		},
		) error {
			if strings.Contains(item.Body, domain.StatusCommentMarker) {
				id := domain.CommentID(item.ID)
				found = &id
				return errFound
			}
			return nil
		})
	if err != nil && !errors.Is(err, errFound) {
		return nil, fmt.Errorf("finding the status comment on %s: %w", entry, err)
	}
	return found, nil
}

// ReplyToComment implements the port.
func (r *Repository) ReplyToComment(ctx context.Context, entry domain.PullRequestNumber, body string) error {
	err := r.Client.Post(ctx, r.path(fmt.Sprintf("/issues/%d/comments", entry)), map[string]string{"body": body}, nil)
	return doing(err, "replying on %s", entry)
}

// AcknowledgeComment implements the port.
func (r *Repository) AcknowledgeComment(ctx context.Context, comment domain.CommentID) error {
	err := r.Client.PostIdempotent(ctx, r.path(fmt.Sprintf("/issues/comments/%d/reactions", comment)),
		map[string]string{"content": "+1"}, nil)
	return doing(err, "acknowledging comment %d", comment)
}

// SetCommitStatus implements the port.
func (r *Repository) SetCommitStatus(ctx context.Context, commit domain.CommitSHA, state domain.CommitStatusState,
	description string,
) error {
	err := r.Client.PostIdempotent(ctx, r.path("/statuses/"+string(commit)), map[string]string{
		"state": string(state), "context": domain.CommitStatusContext, "description": description,
	}, nil)
	return doing(err, "setting the commit status on %s", commit.Short())
}

// AddLabels implements the port.
func (r *Repository) AddLabels(ctx context.Context, entry domain.PullRequestNumber, labels []domain.LabelName) error {
	err := r.Client.PostIdempotent(ctx, r.path(fmt.Sprintf("/issues/%d/labels", entry)), map[string]any{"labels": labels}, nil)
	return doing(err, "labelling %s", entry)
}

// RemoveLabel implements the port; a label already gone answers 404.
func (r *Repository) RemoveLabel(ctx context.Context, entry domain.PullRequestNumber, label domain.LabelName) (bool, error) {
	err := r.Client.Delete(ctx, r.path(fmt.Sprintf("/issues/%d/labels/%s", entry, Quote(string(label)))))
	if StatusOf(err) == http.StatusNotFound {
		return false, nil
	}
	return err == nil, doing(err, "removing the label %s from %s", label, entry)
}

// ClosePullRequest implements the port.
func (r *Repository) ClosePullRequest(ctx context.Context, entry domain.PullRequestNumber) error {
	err := r.Client.Patch(ctx, r.path(fmt.Sprintf("/pulls/%d", entry)), map[string]string{"state": "closed"}, nil)
	return doing(err, "closing %s", entry)
}

// RetargetPullRequest implements the port.
func (r *Repository) RetargetPullRequest(ctx context.Context, entry domain.PullRequestNumber,
	base domain.BranchName,
) error {
	err := r.Client.Patch(ctx, r.path(fmt.Sprintf("/pulls/%d", entry)), map[string]string{"base": string(base)}, nil)
	return doing(err, "retargeting %s to %s", entry, base)
}

// DisableAutoMerge implements the port.
func (r *Repository) DisableAutoMerge(ctx context.Context, nodeID string) error {
	err := r.Client.Mutate(ctx,
		"mutation($id: ID!) { disablePullRequestAutoMerge(input: {pullRequestId: $id}) { clientMutationId } }",
		map[string]any{"id": nodeID}, nil)
	return doing(err, "turning off auto-merge")
}

// RerunFailedJobs implements the port. GitHub refuses a workflow run that
// has not completed, one too old to rerun, or a token that may not rerun
// it. A refusal is logged, not returned: the next reconcile sees the run
// completed with its failed checks unchanged, and asks again while the
// batch has attempts left. A rate limit's 403 is not that refusal, and is
// returned.
func (r *Repository) RerunFailedJobs(ctx context.Context, workflowRun domain.WorkflowRunID) error {
	err := r.Client.Post(ctx, r.path(fmt.Sprintf("/actions/runs/%d/rerun-failed-jobs", workflowRun)), map[string]any{}, nil)
	if StatusOf(err) == http.StatusForbidden && !RateLimited(err) {
		slog.Warn("GitHub refused the rerun", "workflow_run", workflowRun, "error", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("rerunning the failed jobs of workflow run %d: %w", workflowRun, err)
	}
	return nil
}

// WorkflowRunGoing implements the port. A workflow run GitHub no longer
// has is not going.
func (r *Repository) WorkflowRunGoing(ctx context.Context, workflowRun domain.WorkflowRunID) (bool, error) {
	var run struct {
		Status string `json:"status"`
	}
	err := r.Client.Get(ctx, r.path(fmt.Sprintf("/actions/runs/%d", workflowRun)), &run)
	switch {
	case StatusOf(err) == http.StatusNotFound:
		return false, nil
	case err != nil:
		return false, fmt.Errorf("reading workflow run %d: %w", workflowRun, err)
	}
	return run.Status != "completed", nil
}

// CancelOwnChecks implements the port: it cancels the pull request's
// workflow runs of the check workflows on its head that have not finished.
// One that finished meanwhile is refused with 409, and left as it is, so a
// cancel sent twice is as one and is sent again after a 5xx.
func (r *Repository) CancelOwnChecks(ctx context.Context, entry domain.PullRequestNumber, head domain.CommitSHA) error {
	var going []int64
	err := Paginate(ctx, r.Client, r.path("/actions/runs?event=pull_request&head_sha="+url.QueryEscape(string(head))),
		"workflow_runs", func(run struct {
			ID           int64  `json:"id"`
			Path         string `json:"path"`
			Status       string `json:"status"`
			PullRequests []struct {
				Number int `json:"number"`
			} `json:"pull_requests"`
		},
		) error {
			workflow := path.Base(strings.SplitN(run.Path, "@", 2)[0])
			if run.Status == "completed" || !slices.Contains(r.Settings.CheckWorkflows, workflow) {
				return nil
			}
			// A run listing no pull request is one GitHub could not tie to
			// it (a fork's); the head is the entry's either way.
			ours := len(run.PullRequests) == 0
			for _, pullRequest := range run.PullRequests {
				ours = ours || domain.PullRequestNumber(pullRequest.Number) == entry
			}
			if !ours {
				return nil
			}
			going = append(going, run.ID)
			return nil
		})
	if err != nil {
		return fmt.Errorf("listing %s's workflow runs on %s: %w", entry, head.Short(), err)
	}
	for _, id := range going {
		err := r.Client.PostIdempotent(ctx, r.path(fmt.Sprintf("/actions/runs/%d/cancel", id)), map[string]any{}, nil)
		if StatusOf(err) == http.StatusConflict {
			continue
		}
		if err != nil {
			return fmt.Errorf("cancelling workflow run %d: %w", id, err)
		}
	}
	return nil
}

// DispatchWorkflow implements the port.
func (r *Repository) DispatchWorkflow(ctx context.Context, workflow string, ref domain.BranchName) error {
	err := r.Client.Post(ctx, r.path("/actions/workflows/"+Quote(workflow)+"/dispatches"),
		map[string]string{"ref": string(ref)}, nil)
	return doing(err, "dispatching %s on %s", workflow, ref)
}

// changedFilesOf are the paths a pull request changes: those read with it
// when they are all of them, and otherwise every page of them over REST.
func (r *Repository) changedFilesOf(ctx context.Context, node pullRequestNode) ([]string, error) {
	if node.Files == nil || node.Files.PageInfo.HasNextPage {
		return r.changedFiles(ctx, domain.PullRequestNumber(node.Number))
	}
	var files []string
	for _, file := range node.Files.Nodes {
		files = append(files, file.Path)
	}
	return files, nil
}

// changedFiles are the paths a pull request changes (GitHub lists at most
// 3000).
func (r *Repository) changedFiles(ctx context.Context, number domain.PullRequestNumber) ([]string, error) {
	var files []string
	err := Paginate(ctx, r.Client, r.path(fmt.Sprintf("/pulls/%d/files", number)), "", func(file struct {
		Filename string `json:"filename"`
	},
	) error {
		files = append(files, file.Filename)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading %s's changed files: %w", number, err)
	}
	return files, nil
}
