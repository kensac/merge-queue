package fakegithub

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// TestMain keeps git from reading the developer's configuration, once for
// the process so the tests can run in parallel.
func TestMain(m *testing.M) {
	cleanup, err := testutil.IsolateProcess()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// request sends one request to the fake as the queue would and returns the
// body of its answer.
func request(t *testing.T, f *Fake, method, path, body string) string {
	t.Helper()
	req, err := http.NewRequest(method, f.URL()+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer token")
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("%s %s answered %d: %s", method, path, response.StatusCode, data)
	}
	return string(data)
}

// A query is a read whatever its variables say: a queue label may well
// contain the word the fake once searched the whole body for.
func TestAQueryWhoseVariablesSayMutationIsNotAWrite(t *testing.T) {
	t.Parallel()
	f := New(t, testutil.NewRemote(t).Bare)
	query, err := json.Marshal(map[string]any{
		"query":     "query($labels: [String!]) { repository { pullRequests(states: OPEN, labels: $labels) { nodes { number } } } }",
		"variables": map[string]any{"labels": []string{"mutation-tested"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request(t, f, http.MethodPost, graphqlPath, string(query))
	if writes := f.Writes(); len(writes) != 0 {
		t.Fatalf("a query was counted as a write: %v", writes)
	}
	mutation, err := json.Marshal(map[string]any{
		"query":     "mutation($id: ID!) { disablePullRequestAutoMerge(input: {pullRequestId: $id}) { clientMutationId } }",
		"variables": map[string]any{"id": "PR_0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	request(t, f, http.MethodPost, graphqlPath, string(mutation))
	if writes := f.Writes(); len(writes) != 1 {
		t.Fatalf("writes = %v, want the one mutation", writes)
	}
}

// The queue orders checks by comparing these times as strings, so a world
// that lives past an hour must still get real, ascending times.
func TestTheClockStaysATimePastAnHour(t *testing.T) {
	t.Parallel()
	f := &Fake{}
	const secondsInAnHour = 60 * 60
	f.clock = secondsInAnHour - 2
	before, hour := f.tick(), f.tick()
	if before != "2026-01-01T00:59:59Z" || hour != "2026-01-01T01:00:00Z" {
		t.Fatalf("the clock read %s and then %s across the hour", before, hour)
	}
	// One hundred minutes is where an unbounded minutes field grows a
	// digit and sorts before the times that preceded it.
	const secondsInAHundredMinutes = 100 * 60
	f.clock = secondsInAHundredMinutes - 2
	if earlier, later := f.tick(), f.tick(); earlier >= later {
		t.Fatalf("%s does not sort before %s", earlier, later)
	}
}

// GitHub's pulls list holds no issues, and its head filter names the
// owner of the head repository: a fork's branch does not match this
// repository's branch of the same name.
func TestThePullsListHoldsNoIssuesAndFiltersHeadsByOwner(t *testing.T) {
	t.Parallel()
	remote := testutil.NewRemote(t)
	f := New(t, remote.Bare)
	main := remote.Ref("refs/heads/main")
	f.AddPullRequest(&PullRequest{Number: 1, Head: remote.PullRequest(1, main, map[string]string{"a.txt": "a\n"}), HeadRef: "feature-x"})
	f.AddPullRequest(&PullRequest{Number: 2, Head: remote.PullRequest(2, main, map[string]string{"b.txt": "b\n"}), HeadRef: "feature-x", HeadRepo: "someone/r"})
	f.AddIssue(3, "An issue")

	owner, _, _ := strings.Cut(Repository, "/")
	for path, want := range map[string][]int{
		"/repos/" + Repository + "/pulls?state=all":                              {2, 1},
		"/repos/" + Repository + "/pulls?state=all&head=" + owner + ":feature-x": {1},
		"/repos/" + Repository + "/pulls?state=all&head=someone:feature-x":       {2},
	} {
		var listed []struct {
			Number int `json:"number"`
		}
		if err := json.Unmarshal([]byte(request(t, f, http.MethodGet, path, "")), &listed); err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, pullRequest := range listed {
			got = append(got, pullRequest.Number)
		}
		if !slices.Equal(got, want) {
			t.Errorf("GET %s listed %v, want %v", path, got, want)
		}
	}
}
