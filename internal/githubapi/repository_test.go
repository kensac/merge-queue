package githubapi_test

import (
	"context"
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
	client.Sleep = func(time.Duration) {}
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
