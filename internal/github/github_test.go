package github_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/kensac/merge-queue/internal/github"
)

func client(t *testing.T, handler http.HandlerFunc) (*github.Client, *[]time.Duration) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := github.New("token", "o/r", server.URL)
	var waits []time.Duration
	c.Sleep = func(d time.Duration) { waits = append(waits, d) }
	return c, &waits
}

func TestATransientFailureIsRetriedWithBackoff(t *testing.T) {
	calls := 0
	c, waits := client(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(502)
			return
		}
		_, _ = fmt.Fprint(w, `{"ok": true}`)
	})
	var out struct{ OK bool }
	if err := c.Get(context.Background(), "/x", &out); err != nil || !out.OK {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	if !slices.Equal(*waits, []time.Duration{2 * time.Second, 4 * time.Second}) {
		t.Fatalf("waits = %v", *waits)
	}
}

func TestTheSecondaryRateLimitWaitsAsLongAsGitHubSays(t *testing.T) {
	calls := 0
	c, waits := client(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(403)
			_, _ = fmt.Fprint(w, `{"message": "You have exceeded a secondary rate limit"}`)
			return
		}
		w.WriteHeader(204)
	})
	if err := c.Delete(context.Background(), "/x"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*waits, []time.Duration{7 * time.Second}) {
		t.Fatalf("waits = %v", *waits)
	}
}

func TestAClientErrorIsNotRetriedAndKeepsItsStatus(t *testing.T) {
	calls := 0
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(422)
		_, _ = fmt.Fprint(w, `{"message": "Update is not a fast forward"}`)
	})
	err := c.Patch(context.Background(), "/x", map[string]string{"sha": "a"}, nil)
	if github.StatusOf(err) != 422 || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestPersistentFailureGivesUpAfterThreeAttempts(t *testing.T) {
	calls := 0
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(503) })
	if err := c.Get(context.Background(), "/x", nil); github.StatusOf(err) != 503 || calls != 3 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestPaginationFollowsTheLinkHeader(t *testing.T) {
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/items?page=2&per_page=100>; rel="next", <x>; rel="last"`, "http://"+r.Host))
			_, _ = fmt.Fprint(w, `{"items": [1, 2]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"items": [3]}`)
	})
	var got []int
	err := github.Paginate(context.Background(), c, "/items", "items", func(n int) error { got = append(got, n); return nil })
	if err != nil || !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("got = %v, err = %v", got, err)
	}
}

func TestGraphQLErrorsAreErrors(t *testing.T) {
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"data": null, "errors": [{"message": "bad"}]}`)
	})
	if err := c.GraphQL(context.Background(), "query", nil, nil); err == nil {
		t.Fatal("a GraphQL error was ignored")
	}
}

func TestRequestsCarryTheTokenAndAPIVersion(t *testing.T) {
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("X-GitHub-Api-Version") == "" {
			w.WriteHeader(401)
		}
	})
	if err := c.Get(context.Background(), c.Repo("/x"), nil); err != nil {
		t.Fatal(err)
	}
	if c.Owner() != "o" || c.Repo("/pulls") != "/repos/o/r/pulls" || github.Quote("a/b c") != "a%2Fb%20c" {
		t.Fatal("paths are built wrong")
	}
}
