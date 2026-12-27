package githubapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
)

func client(t *testing.T, handler http.HandlerFunc) (*githubapi.Client, *[]time.Duration) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c := githubapi.New("token", "o/r", server.URL)
	var waits []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	return c, &waits
}

func TestATransientFailureIsRetriedWithBackoff(t *testing.T) {
	t.Parallel()
	calls := 0
	c, waits := client(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = fmt.Fprint(w, `{"ok": true}`)
	})
	var out struct{ OK bool }
	if err := c.Get(context.Background(), "/x", &out); err != nil || !out.OK {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	if !slices.Equal(*waits, []time.Duration{githubapi.FirstBackoff, 2 * githubapi.FirstBackoff}) {
		t.Fatalf("waits = %v", *waits)
	}
}

func TestTheSecondaryRateLimitWaitsAsLongAsGitHubSays(t *testing.T) {
	t.Parallel()
	calls := 0
	c, waits := client(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"message": "You have exceeded a secondary rate limit"}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if err := c.Delete(context.Background(), "/x"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*waits, []time.Duration{7 * time.Second}) {
		t.Fatalf("waits = %v", *waits)
	}
}

// Waiting out a rate limit holds the queue's single runner. One that asks
// for longer than the queue waits, or names no wait at all (GitHub's guidance
// is then at least a minute), fails the request at once, and says it was a
// rate limit.
func TestARateLimitAskingForTooLongOrNoWaitFailsWithoutWaiting(t *testing.T) {
	t.Parallel()
	tooLong := fmt.Sprint(int(githubapi.LongestWait/time.Second) + 1)
	for name, retryAfter := range map[string]string{"too long": tooLong, "no wait named": "", "zero": "0", "negative": "-5"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			c, waits := client(t, func(w http.ResponseWriter, _ *http.Request) {
				calls++
				if retryAfter != "" {
					w.Header().Set("Retry-After", retryAfter)
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"message": "You have exceeded a secondary rate limit"}`)
			})
			err := c.Get(context.Background(), "/x", nil)
			if !githubapi.RateLimited(err) || calls != 1 || len(*waits) != 0 {
				t.Fatalf("err = %v, calls = %d, waits = %v", err, calls, *waits)
			}
		})
	}
	calls := 0
	c, waits := client(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Retry-After", fmt.Sprint(int(githubapi.LongestWait/time.Second)))
		w.WriteHeader(http.StatusTooManyRequests)
	})
	err := c.Get(context.Background(), "/x", nil)
	if !githubapi.RateLimited(err) || calls != c.Attempts || !slices.Equal(*waits, []time.Duration{githubapi.LongestWait, githubapi.LongestWait}) {
		t.Fatalf("the longest wait given: err = %v, calls = %d, waits = %v", err, calls, *waits)
	}
}

// A run that is cancelled, or a watch past its deadline, does not sit out
// the wait before another attempt.
func TestACancelledContextEndsTheWaitBetweenAttempts(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusBadGateway) })
	c.Sleep = func(ctx context.Context, _ time.Duration) error { cancel(); return context.Cause(ctx) }
	if err := c.Get(ctx, "/x", nil); !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
	// The client's own wait is the one that ends: an hour, on a context
	// already cancelled.
	real := githubapi.New("token", "o/r", "")
	if err := real.Sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("the wait on a cancelled context: %v", err)
	}
	if err := real.Sleep(context.Background(), time.Nanosecond); err != nil {
		t.Fatalf("a wait that ran out: %v", err)
	}
}

func TestAClientErrorIsNotRetriedAndKeepsItsStatus(t *testing.T) {
	t.Parallel()
	calls := 0
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = fmt.Fprint(w, `{"message": "Update is not a fast forward"}`)
	})
	err := c.Patch(context.Background(), "/x", map[string]string{"sha": "a"}, nil)
	if githubapi.StatusOf(err) != 422 || calls != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

// An error quotes the start of GitHub's answer, and never half a character
// of it.
func TestAnErrorQuotesTheStartOfALongAnswerInWholeCharacters(t *testing.T) {
	t.Parallel()
	long := "a" + strings.Repeat("é", 1000)
	message := (&githubapi.Error{Status: 422, Method: "GET", Path: "/x", Body: long}).Error()
	if !utf8.ValidString(message) || len(message) >= len(long) || !strings.HasPrefix(message, "GET /x -> 422: aé") {
		t.Fatalf("message = %q", message)
	}
	if short := (&githubapi.Error{Status: 404, Method: "GET", Path: "/x", Body: "gone"}).Error(); short != "GET /x -> 404: gone" {
		t.Fatalf("message = %q", short)
	}
}

func TestPersistentFailureGivesUpAfterThreeAttempts(t *testing.T) {
	t.Parallel()
	calls := 0
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusServiceUnavailable) })
	if err := c.Get(context.Background(), "/x", nil); githubapi.StatusOf(err) != 503 || calls != 3 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

// A 5xx does not say whether GitHub applied a POST, and sending it again
// could make a second comment or pull request: the POST fails instead, and
// the next reconcile finds what it made.
func TestAPostThatMayHaveBeenAppliedIsNotSentAgain(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); w.WriteHeader(http.StatusBadGateway) })
	if err := c.Post(context.Background(), "/x", map[string]string{"body": "b"}, nil); githubapi.StatusOf(err) != 502 || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls.Load())
	}
	mutation := "mutation { disablePullRequestAutoMerge(input: {}) { clientMutationId } }"
	if err := c.Mutate(context.Background(), mutation, nil, nil); githubapi.StatusOf(err) != 502 || calls.Load() != 2 {
		t.Fatalf("a mutation: err = %v, calls = %d", err, calls.Load())
	}
}

// A lost answer (here the connection closing before one) says no more than
// a 5xx about whether the POST was applied.
func TestAPostWhoseAnswerWasLostIsNotSentAgain(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	})
	if err := c.Post(context.Background(), "/x", nil, nil); err == nil || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls.Load())
	}
	if err := c.Get(context.Background(), "/x", nil); err == nil || calls.Load() != int32(1+c.Attempts) {
		t.Fatalf("a GET: err = %v, calls = %d", err, calls.Load())
	}
}

// An answer that ends before its body does (the connection reset, or the
// timeout passing, in the middle of a large page) is as lost as one that
// never came: a GET is sent again, and a POST, which GitHub applied, is not.
func TestAnAnswerLostWhileItsBodyIsReadIsSentAgainUnlessItIsAPost(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	truncated := int32(2)
	c, waits := client(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) > truncated {
			_, _ = fmt.Fprint(w, `{"ok": true}`)
			return
		}
		// More is promised than is sent before the connection closes.
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"ok": `)
		w.(http.Flusher).Flush()
		if connection, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = connection.Close()
		}
	})
	var out struct{ OK bool }
	if err := c.Get(context.Background(), "/x", &out); err != nil || !out.OK || calls.Load() != truncated+1 {
		t.Fatalf("a GET: out = %+v, err = %v, calls = %d", out, err, calls.Load())
	}
	if !slices.Equal(*waits, []time.Duration{githubapi.FirstBackoff, 2 * githubapi.FirstBackoff}) {
		t.Fatalf("waits = %v", *waits)
	}
	calls.Store(0)
	if err := c.Post(context.Background(), "/x", map[string]string{"body": "b"}, nil); err == nil || calls.Load() != 1 {
		t.Fatalf("a POST: err = %v, calls = %d", err, calls.Load())
	}
}

// What a repeat cannot double is still sent again: a GraphQL query, a POST
// that applying twice leaves as applying once, and any POST the secondary
// rate limit refused, which GitHub did not apply.
func TestARepeatableRequestIsSentAgainAfterA5xx(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) % 2 {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = fmt.Fprint(w, `{"data": {}}`)
		}
	})
	if err := c.GraphQL(context.Background(), "query { viewer { login } }", nil, nil); err != nil || calls.Load() != 2 {
		t.Fatalf("a query: err = %v, calls = %d", err, calls.Load())
	}
	if err := c.PostIdempotent(context.Background(), "/statuses/a", map[string]string{"state": "pending"}, nil); err != nil || calls.Load() != 4 {
		t.Fatalf("an idempotent POST: err = %v, calls = %d", err, calls.Load())
	}
	limited, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 5 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	if err := limited.Post(context.Background(), "/x", nil, nil); err != nil || calls.Load() != 6 {
		t.Fatalf("a rate-limited POST: err = %v, calls = %d", err, calls.Load())
	}
}

func TestPaginationFollowsTheLinkHeader(t *testing.T) {
	t.Parallel()
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", fmt.Sprintf(`<%s/items?page=2&per_page=100>; rel="next", <x>; rel="last"`, "http://"+r.Host))
			_, _ = fmt.Fprint(w, `{"items": [1, 2]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"items": [3]}`)
	})
	var got []int
	err := githubapi.Paginate(context.Background(), c, "/items", "items", func(n int) error { got = append(got, n); return nil })
	if err != nil || !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("got = %v, err = %v", got, err)
	}
}

func TestGraphQLErrorsAreErrors(t *testing.T) {
	t.Parallel()
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"data": null, "errors": [{"message": "bad"}]}`)
	})
	if err := c.GraphQL(context.Background(), "query", nil, nil); err == nil {
		t.Fatal("a GraphQL error was ignored")
	}
}

// GraphQL is under the API root unless the client is told where it is, as
// on GitHub Enterprise Server; an error names it the same either way.
func TestGraphQLIsPostedToItsOwnURLWhenOneIsSet(t *testing.T) {
	t.Parallel()
	var paths []string
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		_, _ = fmt.Fprint(w, `{"data": {}, "errors": [{"message": "bad"}]}`)
	})
	_ = c.GraphQL(context.Background(), "query { viewer { login } }", nil, nil)
	c.GraphQLURL = c.API + "/api/graphql"
	c.API += "/api/v3"
	err := c.GraphQL(context.Background(), "query { viewer { login } }", nil, nil)
	if !slices.Equal(paths, []string{"POST /graphql", "POST /api/graphql"}) {
		t.Fatalf("posted to %v", paths)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "POST /graphql -> 200: ") {
		t.Fatalf("err = %v", err)
	}
	if err := c.Get(context.Background(), "/x", nil); err != nil || paths[2] != "GET /api/v3/x" {
		t.Fatalf("a REST request went to %v, err = %v", paths, err)
	}
}

func TestRequestsCarryTheTokenAndAPIVersion(t *testing.T) {
	t.Parallel()
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("X-GitHub-Api-Version") == "" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	if err := c.Get(context.Background(), c.Repo("/x"), nil); err != nil {
		t.Fatal(err)
	}
	if c.Owner() != "o" || c.Repo("/pulls") != "/repos/o/r/pulls" || githubapi.Quote("a/b c") != "a%2Fb%20c" {
		t.Fatal("paths are built wrong")
	}
}

func TestProtectionPayloadsParseWithAndWithoutApps(t *testing.T) {
	t.Parallel()
	var withApps, withoutApps githubapi.ProtectionChecks
	_ = json.Unmarshal([]byte(`{"contexts": ["a"], "checks": [{"context": "a", "app_id": 5}]}`), &withApps)
	_ = json.Unmarshal([]byte(`{"contexts": ["a"]}`), &withoutApps)
	if got := githubapi.RequirementsOfProtection(withApps); !slices.Equal(got, []domain.CheckRequirement{{Name: "a", App: 5}}) {
		t.Fatalf("with apps = %v", got)
	}
	if got := githubapi.RequirementsOfProtection(withoutApps); !slices.Equal(got, []domain.CheckRequirement{{Name: "a"}}) {
		t.Fatalf("without apps = %v", got)
	}
	var rules []githubapi.Rule
	_ = json.Unmarshal([]byte(`[{"type": "pull_request"}, {"type": "required_status_checks",
		"parameters": {"required_status_checks": [{"context": "b"}, {"context": "c", "integration_id": 9}]}}]`), &rules)
	want := []domain.CheckRequirement{{Name: "b"}, {Name: "c", App: 9}}
	if got := githubapi.RequirementsOfRules(rules); !slices.Equal(got, want) {
		t.Fatalf("rules = %v", got)
	}
}

// A GET asked again carries the last answer's ETag, and a 304 (which costs
// nothing against the rate limit) gives back that answer.
func TestAnUnchangedAnswerIsAskedForByItsETag(t *testing.T) {
	t.Parallel()
	var asked []string
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Get("If-None-Match"))
		w.Header().Set("X-RateLimit-Limit", "1000")
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprint(1000-len(asked)))
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = fmt.Fprint(w, `{"n": 7}`)
	})
	for range 2 {
		var out struct{ N int }
		if err := c.Get(context.Background(), "/x", &out); err != nil || out.N != 7 {
			t.Fatalf("out = %+v, err = %v", out, err)
		}
	}
	if !slices.Equal(asked, []string{"", `"v1"`}) {
		t.Fatalf("If-None-Match sent = %q", asked)
	}
	if remaining, limit := c.RateLimit(); remaining != 998 || limit != 1000 {
		t.Fatalf("rate limit = %d of %d", remaining, limit)
	}
}

// A paged list asked again is unchanged a page at a time: the 304 for page
// one carries no Link header, and page two is found from the one kept with
// the answer.
func TestAnUnchangedPageStillLeadsToTheNextPage(t *testing.T) {
	t.Parallel()
	notModified := 0
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		page := r.URL.Query().Get("page")
		etag := `"page-` + page + `"`
		if r.Header.Get("If-None-Match") == etag {
			notModified++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		if page == "" {
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/items?page=2>; rel="next"`, r.Host))
			_, _ = fmt.Fprint(w, `[1, 2]`)
			return
		}
		_, _ = fmt.Fprint(w, `[3]`)
	})
	for round := range 2 {
		var got []int
		err := githubapi.Paginate(context.Background(), c, "/items", "", func(n int) error { got = append(got, n); return nil })
		if err != nil || !slices.Equal(got, []int{1, 2, 3}) {
			t.Fatalf("round %d: got = %v, err = %v", round, got, err)
		}
	}
	if notModified != 2 {
		t.Fatalf("%d pages were answered as unchanged, want both pages of the second round", notModified)
	}
}

// The answer kept for a GET is given back only for a 304. A changed answer
// replaces it, and an error is the error: never the answer GitHub gave
// before it.
func TestAKeptAnswerIsReplacedByAChangedOneAndNeverStandsInForAnError(t *testing.T) {
	t.Parallel()
	type reply struct {
		status int
		etag   string
		body   string
	}
	replies := []reply{
		{http.StatusOK, `"v1"`, `{"n": 1}`},
		{http.StatusOK, `"v2"`, `{"n": 2}`},
		{http.StatusNotModified, "", ""},
		{http.StatusNotFound, "", `{"message": "Not Found"}`},
		{http.StatusNotModified, "", ""},
	}
	var asked []string
	c, _ := client(t, func(w http.ResponseWriter, r *http.Request) {
		next := replies[len(asked)]
		asked = append(asked, r.Header.Get("If-None-Match"))
		if next.etag != "" {
			w.Header().Set("ETag", next.etag)
		}
		w.WriteHeader(next.status)
		_, _ = fmt.Fprint(w, next.body)
	})
	read := func() (int, error) {
		out := struct{ N int }{N: -1}
		err := c.Get(context.Background(), "/x", &out)
		return out.N, err
	}
	for i, want := range []struct{ n, status int }{{1, 0}, {2, 0}, {2, 0}, {-1, http.StatusNotFound}, {2, 0}} {
		if n, err := read(); n != want.n || githubapi.StatusOf(err) != want.status {
			t.Fatalf("read %d: n = %d, err = %v; want n = %d, status %d", i, n, err, want.n, want.status)
		}
	}
	if want := []string{"", `"v1"`, `"v2"`, `"v2"`, `"v2"`}; !slices.Equal(asked, want) {
		t.Fatalf("If-None-Match sent = %q, want %q", asked, want)
	}
}

// A 5xx on a GET with a kept answer is retried and then returned, like any
// other.
func TestAServerErrorOnAGetWithAKeptAnswerIsTheError(t *testing.T) {
	t.Parallel()
	calls := 0
	c, _ := client(t, func(w http.ResponseWriter, _ *http.Request) {
		if calls++; calls > 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = fmt.Fprint(w, `{"n": 1}`)
	})
	out := struct{ N int }{}
	if err := c.Get(context.Background(), "/x", &out); err != nil || out.N != 1 {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	out.N = -1
	err := c.Get(context.Background(), "/x", &out)
	if githubapi.StatusOf(err) != http.StatusInternalServerError || out.N != -1 || calls != 1+c.Attempts {
		t.Fatalf("out = %+v, err = %v, calls = %d", out, err, calls)
	}
}
