package githubapi_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
)

const (
	head      = "1111111111111111111111111111111111111111"
	oldCommit = "2222222222222222222222222222222222222222"
)

// repository is the adapter over a fake GitHub that serves pageSize items a
// page. Nothing here reads git, so the fake needs no repository behind it.
func repository(t *testing.T, pageSize int) (*githubapi.Repository, *fakegithub.Fake) {
	t.Helper()
	gh := fakegithub.New(t, t.TempDir())
	gh.PageSize = pageSize
	client := githubapi.New("token", fakegithub.Repository, gh.URL())
	client.Sleep = func(context.Context, time.Duration) error { return nil }
	return &githubapi.Repository{Client: client, PullRequestClient: client,
		Settings: githubapi.RepositorySettings{Base: "main"}}, gh
}

func names(checks []domain.Check) []string {
	var out []string
	for _, check := range checks {
		out = append(out, string(check.Name))
	}
	slices.Sort(out)
	return out
}

// The combined status pages its statuses as the check runs page theirs, so
// a context past the first page still counts.
func TestChecksOnReadsEveryPageOfCheckRunsAndStatuses(t *testing.T) {
	t.Parallel()
	r, gh := repository(t, 2)
	gh.Pass(head, "run-a", "run-b", "run-c")
	for _, context := range []string{"status-a", "status-b", "status-c"} {
		gh.SetStatus(head, context, "success")
	}
	checks, err := r.ChecksOn(context.Background(), head)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"run-a", "run-b", "run-c", "status-a", "status-b", "status-c"}
	if got := names(checks); !slices.Equal(got, want) {
		t.Fatalf("checks = %v, want %v", got, want)
	}
}

// A pull request is judged on its rollup only when the rollup is complete
// and was read on the head; otherwise on the head's checks read over REST.
func TestAPullRequestIsJudgedOnItsRollupOnlyWhenItIsCompleteAndOnTheHead(t *testing.T) {
	t.Parallel()
	requirements := []domain.CheckRequirement{{Name: "a"}, {Name: "b"}}
	for _, test := range []struct {
		name     string
		pageSize int
		setUp    func(gh *fakegithub.Fake, pullRequest *fakegithub.PullRequest)
		outcome  domain.Outcome
		viaREST  bool
	}{
		{
			name: "complete, on the head", pageSize: 100,
			setUp:   func(gh *fakegithub.Fake, _ *fakegithub.PullRequest) { gh.Pass(head, "a", "b") },
			outcome: domain.Passed,
		},
		{
			// The rollup's one page holds only a; b passed on the next.
			name: "truncated", pageSize: 1,
			setUp:   func(gh *fakegithub.Fake, _ *fakegithub.PullRequest) { gh.Pass(head, "a", "b") },
			outcome: domain.Passed, viaREST: true,
		},
		{
			// GraphQL still reports the commit before the push, which passed.
			name: "on an older commit", pageSize: 100,
			setUp: func(gh *fakegithub.Fake, pullRequest *fakegithub.PullRequest) {
				gh.Pass(oldCommit, "a", "b")
				gh.Pass(head, "a")
				gh.SetCheck(head, "b", "failure")
				pullRequest.RollupCommit = oldCommit
			},
			outcome: domain.Failed, viaREST: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			r, gh := repository(t, test.pageSize)
			pullRequest := &fakegithub.PullRequest{Number: 1, State: "OPEN", Base: "main", HeadRef: "feature-1",
				HeadRepo: fakegithub.Repository, Head: head}
			gh.PullRequests[1] = pullRequest
			test.setUp(gh, pullRequest)
			read, err := r.PullRequests(context.Background(), []domain.PullRequestNumber{1}, requirements)
			if err != nil {
				t.Fatal(err)
			}
			if got := read[1].OwnVerdict.Outcome; got != test.outcome {
				t.Fatalf("verdict = %s, want %s", got, test.outcome)
			}
			viaREST := slices.ContainsFunc(gh.Calls, func(call fakegithub.Call) bool {
				return strings.Contains(call.Path, "/commits/"+head+"/check-runs")
			})
			if viaREST != test.viaREST {
				t.Fatalf("read the checks over REST = %t, want %t", viaREST, test.viaREST)
			}
		})
	}
}

// rateLimits are the two refusals GitHub answers with a 403 that say nothing
// about the token: the secondary limit, and the primary limit used up, which
// sends no Retry-After.
var rateLimits = []struct {
	name   string
	refuse func(w http.ResponseWriter)
}{
	{"the secondary limit", func(w http.ResponseWriter) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"message": "You have exceeded a secondary rate limit"}`)
	}},
	{"the primary limit", func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Limit", "1000")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"message": "API rate limit exceeded for installation ID 1"}`)
	}},
}

// A source the token cannot see answers 403 and is left out. A rate limit
// answers 403 too, and leaving that source out would judge against fewer
// required checks than the base has: the read fails instead.
func TestARateLimitedRequirementSourceFailsTheReadAndIsNotLeftOut(t *testing.T) {
	t.Parallel()
	sources := []domain.RequirementSource{domain.SourceProtection, domain.SourceBranch, domain.SourceRulesets}
	serve := func(refuseRules func(w http.ResponseWriter)) *githubapi.Repository {
		c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/protection/required_status_checks"):
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"message": "Resource not accessible by integration"}`)
			case strings.Contains(r.URL.Path, "/rules/branches/"):
				refuseRules(w)
			default:
				_, _ = fmt.Fprint(w, `{"protection": {"required_status_checks": {"contexts": ["a"]}}}`)
			}
		})
		return &githubapi.Repository{Client: c, Settings: githubapi.RepositorySettings{Base: "main", RequirementSources: sources}}
	}
	hidden := serve(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"message": "Resource not accessible by integration"}`)
	})
	requirements, err := hidden.CheckRequirements(context.Background())
	if err != nil || !slices.Equal(requirements, []domain.CheckRequirement{{Name: "a"}}) {
		t.Fatalf("a source the token cannot see: requirements = %v, err = %v", requirements, err)
	}
	for _, limit := range rateLimits {
		t.Run(limit.name, func(t *testing.T) {
			t.Parallel()
			requirements, err := serve(limit.refuse).CheckRequirements(context.Background())
			if !githubapi.RateLimited(err) {
				t.Fatalf("requirements = %v, err = %v; want the rate limit's error", requirements, err)
			}
		})
	}
}

// A rerun GitHub refuses is logged and asked for again by a later reconcile;
// one a rate limit refused was never judged, and is an error.
func TestARateLimitedRerunIsAnErrorAndARefusedOneIsNot(t *testing.T) {
	t.Parallel()
	refused, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"message": "This workflow run cannot be rerun"}`)
	})
	if err := (&githubapi.Repository{Client: refused}).RerunFailedJobs(context.Background(), 7); err != nil {
		t.Fatalf("a refused rerun: %v", err)
	}
	for _, limit := range rateLimits {
		t.Run(limit.name, func(t *testing.T) {
			t.Parallel()
			limited, _ := client(t, func(w http.ResponseWriter, _ *http.Request) { limit.refuse(w) })
			err := (&githubapi.Repository{Client: limited}).RerunFailedJobs(context.Background(), 7)
			if !githubapi.RateLimited(err) {
				t.Fatalf("err = %v; want the rate limit's error", err)
			}
		})
	}
}

// The dashboard label does not make an issue the dashboard: anyone who can
// triage can put it on a pull request or another issue. Only an issue whose
// body the queue wrote is written over, and one is opened when there is none.
func TestTheDashboardIsWrittenOnlyOverAnIssueTheQueueWrote(t *testing.T) {
	t.Parallel()
	const label = "merge-queue:dashboard"
	// A page of one, so the dashboard is past the first page of what carries
	// the label.
	r, gh := repository(t, 1)
	dashboard := gh.AddIssue(5, githubapi.DashboardTitle, label)
	dashboard.Body = domain.DashboardMarker + "\nold"
	other := gh.AddIssue(6, "Why is the queue slow?", label)
	other.Body = "It has been an hour."
	pullRequest := &fakegithub.PullRequest{Number: 7, State: "OPEN", Base: "main", HeadRef: "feature", Head: head,
		Body: "Quotes the dashboard: " + domain.DashboardMarker, Labels: []string{label}}
	gh.PullRequests[7] = pullRequest
	description := pullRequest.Body

	body := domain.DashboardMarker + "\nnew"
	if err := r.WriteDashboard(context.Background(), label, body); err != nil {
		t.Fatal(err)
	}
	if dashboard.Body != body || other.Body != "It has been an hour." || pullRequest.Body != description {
		t.Fatalf("dashboard #5 says %q, issue #6 says %q, pull request #7 says %q", dashboard.Body, other.Body, pullRequest.Body)
	}

	// With no dashboard open, one is opened, and found by the next write.
	dashboard.State = "CLOSED"
	for range 2 {
		if err := r.WriteDashboard(context.Background(), label, body); err != nil {
			t.Fatal(err)
		}
	}
	// The newest issue is the one opened.
	opened := gh.PullRequests[slices.Max(slices.Collect(maps.Keys(gh.PullRequests)))]
	if opened.Body != body || len(gh.PullRequests) != 4 || other.Body != "It has been an hour." || pullRequest.Body != description {
		t.Fatalf("opened %+v among %d; issue #6 says %q, pull request #7 says %q", opened, len(gh.PullRequests), other.Body, pullRequest.Body)
	}
}

// An error from the adapter says what the queue was doing, and still carries
// GitHub's status for the callers that act on it.
func TestAnAdapterErrorSaysWhatTheQueueWasDoingAndKeepsGitHubsStatus(t *testing.T) {
	t.Parallel()
	const refused = http.StatusUnprocessableEntity
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(refused)
		_, _ = fmt.Fprint(w, `{"message": "Validation Failed"}`)
	})
	r := &githubapi.Repository{Client: c, PullRequestClient: c}
	ctx := context.Background()
	for doing, do := range map[string]func() error{
		"comparing 1111111 with 2222222":              func() error { _, err := r.Contains(ctx, head, oldCommit); return err },
		"finding the open pull request from feature":  func() error { _, err := r.OpenPullRequestFrom(ctx, "feature"); return err },
		"finding an open pull request into feature":   func() error { _, err := r.HasOpenPullRequestInto(ctx, "feature"); return err },
		"reading octocat's permission":                func() error { _, err := r.Permission(ctx, "octocat"); return err },
		"reading the body of #5":                      func() error { _, err := r.IssueBody(ctx, 5); return err },
		"writing the body of #5":                      func() error { return r.SetIssueBody(ctx, 5, "body") },
		"finding the dashboard issue":                 func() error { return r.WriteDashboard(ctx, "dashboard", "body") },
		"creating the label ready-to-merge":           func() error { return r.CreateLabel(ctx, "ready-to-merge", "0e8a16") },
		"fast-forwarding main to 1111111":             func() error { return r.FastForward(ctx, "main", head) },
		"opening a pull request from batch into main": func() error { return r.OpenPullRequest(ctx, "batch", "main", "title", "body") },
		"finding the status comment on #1":            func() error { _, err := r.WriteStatusComment(ctx, 1, nil, "body"); return err },
		"replying on #1":                              func() error { return r.ReplyToComment(ctx, 1, "body") },
		"acknowledging comment 9":                     func() error { return r.AcknowledgeComment(ctx, 9) },
		"setting the commit status on 1111111":        func() error { return r.SetCommitStatus(ctx, head, domain.StatusPending, "queued") },
		"labelling #1":                                func() error { return r.AddLabels(ctx, 1, []domain.LabelName{"a"}) },
		"removing the label a from #1":                func() error { _, err := r.RemoveLabel(ctx, 1, "a"); return err },
		"closing #1":                                  func() error { return r.ClosePullRequest(ctx, 1) },
		"retargeting #1 to main":                      func() error { return r.RetargetPullRequest(ctx, 1, "main") },
		"turning off auto-merge":                      func() error { return r.DisableAutoMerge(ctx, "PR_1") },
		"rerunning the failed jobs of workflow run 7": func() error { return r.RerunFailedJobs(ctx, 7) },
		"dispatching ci.yml on merge-queue/batch-1":   func() error { return r.DispatchWorkflow(ctx, "ci.yml", "merge-queue/batch-1") },
		"listing the repository's labels":             func() error { _, err := r.MissingLabels(ctx, []domain.LabelName{"a"}); return err },
	} {
		err := do()
		if githubapi.StatusOf(err) != refused || !strings.HasPrefix(err.Error(), doing+": ") {
			t.Errorf("err = %v; want status %d and %q", err, refused, doing)
		}
	}
	// A branch already gone, or one GitHub will not delete twice, is deleted.
	if err := r.DeleteBranch(ctx, "feature"); err != nil {
		t.Errorf("deleting a branch GitHub answers %d for: %v", refused, err)
	}
}

// The pull request token being refused is still that error, under what the
// queue was doing with it.
func TestARefusedPullRequestTokenIsStillThatErrorOnceItSaysWhatWasBeingDone(t *testing.T) {
	t.Parallel()
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	err := (&githubapi.Repository{PullRequestClient: c}).OpenPullRequest(context.Background(), "batch", "main", "title", "body")
	if !errors.Is(err, githubapi.ErrPullRequestToken) || githubapi.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("err = %v", err)
	}
}
