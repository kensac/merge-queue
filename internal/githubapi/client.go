// Package githubapi is a small GitHub REST and GraphQL client over the standard
// library.
package githubapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultAPI is GitHub's REST API root.
const DefaultAPI = "https://api.github.com"

// Error is a request GitHub answered with an error status.
type Error struct {
	Status int
	Method string
	Path   string
	Body   string
	// RateLimited says GitHub refused the request for a rate limit, primary
	// or secondary. It answers 403 for that as it does for a token that may
	// not make the request, and only the first is worth asking again.
	RateLimited bool
}

func (e *Error) Error() string {
	body := e.Body
	if len(body) > 500 {
		body = body[:500]
	}
	return fmt.Sprintf("%s %s -> %d: %s", e.Method, e.Path, e.Status, body)
}

// StatusOf is the HTTP status of a GitHub error, or 0.
func StatusOf(err error) int {
	var gh *Error
	if errors.As(err, &gh) {
		return gh.Status
	}
	return 0
}

// RateLimited reports whether err is GitHub refusing a request for a rate
// limit.
func RateLimited(err error) bool {
	var gh *Error
	return errors.As(err, &gh) && gh.RateLimited
}

// rateLimited reports whether an answer is a rate limit's refusal. The
// secondary limit sends Retry-After or names itself in the body; the primary
// limit does neither reliably, and is known by the answer's own count of
// requests left (not the client's, which another request may have set).
func rateLimited(status int, headers http.Header, body []byte) bool {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return false
	}
	return headers.Get("Retry-After") != "" || headers.Get("X-RateLimit-Remaining") == "0" ||
		strings.Contains(strings.ToLower(string(body)), "rate limit")
}

// Client makes REST and GraphQL calls for one repository.
//
// Transient failures (5xx, and the secondary rate limit's 403/429 with a
// retry hint) are retried with backoff. Three attempts: a transient GitHub
// error clears within seconds, and the next scheduled reconcile is the retry beyond
// that, so a longer loop would only hold the queue's single runner.
//
// A 5xx or a lost answer (a transport error, or the timeout) does not say
// whether GitHub applied the request, so only a request that applying twice
// leaves as applying once is sent again after one: every method but POST,
// a GraphQL query, and PostIdempotent. Any other POST, a mutation sent with
// Mutate among them, returns the error; the reconcile stops, and the next
// finds what the POST made by its marker or branch (docs/design.md,
// invariant 6). The secondary rate limit refuses a request without applying
// it, so a POST it refused is sent again.
type Client struct {
	Token      string
	Repository string
	API        string
	HTTP       *http.Client
	Attempts   int
	// Sleep waits between attempts; tests replace it.
	Sleep func(time.Duration)
	// Calls counts requests made, for the reconcile's summary.
	Calls atomic.Int64

	// cached keeps each GET's last answer by its ETag. Asking again with
	// If-None-Match costs nothing against the rate limit when GitHub answers
	// 304, which is what lets the watch poll every few seconds.
	mu     sync.Mutex
	cached map[string]cachedAnswer
	// remaining and limit are the rate limit GitHub last reported.
	remaining, limit int
}

type cachedAnswer struct {
	etag    string
	headers http.Header
	body    []byte
}

// RateLimit is the primary rate limit GitHub last reported: requests left
// and the hourly limit, both 0 before any answer said.
func (c *Client) RateLimit() (remaining, limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remaining, c.limit
}

func (c *Client) noteRateLimit(headers http.Header) {
	remaining, err1 := strconv.Atoi(headers.Get("X-RateLimit-Remaining"))
	limit, err2 := strconv.Atoi(headers.Get("X-RateLimit-Limit"))
	if err1 != nil || err2 != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remaining, c.limit = remaining, limit
}

func (c *Client) cachedFor(target string) (cachedAnswer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	answer, ok := c.cached[target]
	return answer, ok
}

func (c *Client) cache(target string, answer cachedAnswer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cached == nil {
		c.cached = map[string]cachedAnswer{}
	}
	c.cached[target] = answer
}

// New is a client for one repository.
func New(token, repository, api string) *Client {
	if api == "" {
		api = DefaultAPI
	}
	return &Client{
		Token:      token,
		Repository: repository,
		API:        strings.TrimRight(api, "/"),
		HTTP:       &http.Client{Timeout: 60 * time.Second},
		Attempts:   3,
		Sleep:      time.Sleep,
	}
}

// Repo is a path under the repository: Repo("/pulls") is /repos/o/r/pulls.
func (c *Client) Repo(suffix string) string { return "/repos/" + c.Repository + suffix }

// Owner is the repository's owner.
func (c *Client) Owner() string { owner, _, _ := strings.Cut(c.Repository, "/"); return owner }

// Request makes one call, retrying transient failures, and decodes the JSON
// answer into out (when out is not nil). It returns the response headers.
// A POST is not sent again once GitHub may have applied it.
func (c *Client) Request(ctx context.Context, method, path string, body, out any) (http.Header, error) {
	return c.request(ctx, method, path, body, out, method != http.MethodPost)
}

// request is Request; idempotent says whether the request may be sent again
// after an answer that does not say whether GitHub applied it.
func (c *Client) request(ctx context.Context, method, path string, body, out any, idempotent bool) (http.Header, error) {
	target := path
	if !strings.HasPrefix(path, "http") {
		target = c.API + path
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("%s %s: encoding the body: %w", method, path, err)
		}
	}
	for attempt := 1; ; attempt++ {
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		request, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
		request.Header.Set("Authorization", "Bearer "+c.Token)
		request.Header.Set("Accept", "application/vnd.github+json")
		request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		request.Header.Set("User-Agent", "merge-queue")
		if payload != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		cached, haveCached := cachedAnswer{}, false
		if method == http.MethodGet {
			if cached, haveCached = c.cachedFor(target); haveCached {
				request.Header.Set("If-None-Match", cached.etag)
			}
		}
		c.Calls.Add(1)
		response, err := c.HTTP.Do(request)
		if err != nil {
			if idempotent && attempt < c.Attempts && ctx.Err() == nil {
				slog.Warn("request failed; retrying", "method", method, "path", path, "error", err)
				c.Sleep(backoff(attempt, ""))
				continue
			}
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
		raw, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%s %s: reading the response: %w", method, path, err)
		}
		c.noteRateLimit(response.Header)
		notModified := response.StatusCode == http.StatusNotModified && haveCached
		if notModified {
			raw, response.Header = cached.body, cached.headers
		} else if etag := response.Header.Get("ETag"); method == http.MethodGet && response.StatusCode == http.StatusOK && etag != "" {
			c.cache(target, cachedAnswer{etag: etag, headers: response.Header, body: raw})
		}
		if response.StatusCode >= 300 && !notModified {
			retryAfter := response.Header.Get("Retry-After")
			retryable := (response.StatusCode >= 500 && idempotent) ||
				((response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests) &&
					(strings.Contains(strings.ToLower(string(raw)), "secondary rate limit") || retryAfter != ""))
			if retryable && attempt < c.Attempts {
				wait := backoff(attempt, retryAfter)
				slog.Warn("GitHub refused a request; retrying", "method", method, "path", path,
					"status", response.StatusCode, "wait", wait)
				c.Sleep(wait)
				continue
			}
			return response.Header, &Error{Status: response.StatusCode, Method: method, Path: path, Body: string(raw),
				RateLimited: rateLimited(response.StatusCode, response.Header, raw)}
		}
		if out != nil && len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return response.Header, fmt.Errorf("%s %s: decoding the answer: %w", method, path, err)
			}
		}
		return response.Header, nil
	}
}

func backoff(attempt int, retryAfter string) time.Duration {
	if seconds, err := strconv.Atoi(retryAfter); err == nil {
		return time.Duration(seconds) * time.Second
	}
	return time.Duration(1<<attempt) * time.Second
}

// Get decodes a GET into out.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	_, err := c.Request(ctx, http.MethodGet, path, nil, out)
	return err
}

// Post sends body and decodes the answer into out (which may be nil).
func (c *Client) Post(ctx context.Context, path string, body, out any) error {
	_, err := c.Request(ctx, http.MethodPost, path, body, out)
	return err
}

// PostIdempotent is Post for a POST that GitHub applying twice leaves as
// applying it once (setting a commit status, adding labels, reacting,
// making a git tree or commit, cancelling a workflow run), so it is sent
// again after a 5xx or a lost answer.
func (c *Client) PostIdempotent(ctx context.Context, path string, body, out any) error {
	_, err := c.request(ctx, http.MethodPost, path, body, out, true)
	return err
}

// Patch sends body and decodes the answer into out (which may be nil).
func (c *Client) Patch(ctx context.Context, path string, body, out any) error {
	_, err := c.Request(ctx, http.MethodPatch, path, body, out)
	return err
}

// Put sends body and decodes the answer into out (which may be nil).
func (c *Client) Put(ctx context.Context, path string, body, out any) error {
	_, err := c.Request(ctx, http.MethodPut, path, body, out)
	return err
}

// Delete deletes.
func (c *Client) Delete(ctx context.Context, path string) error {
	_, err := c.Request(ctx, http.MethodDelete, path, nil, nil)
	return err
}

// Paginate calls each for every page of a list, following the Link header.
// key names the list inside an object answer; "" means the answer is the
// list itself.
func Paginate[T any](ctx context.Context, c *Client, path, key string, each func(T) error) error {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	next := path + separator + "per_page=100"
	for next != "" {
		var raw json.RawMessage
		headers, err := c.Request(ctx, http.MethodGet, next, nil, &raw)
		if err != nil {
			return err
		}
		var items []T
		if key == "" {
			err = json.Unmarshal(raw, &items)
		} else {
			var wrapped map[string]json.RawMessage
			if err = json.Unmarshal(raw, &wrapped); err == nil {
				err = json.Unmarshal(wrapped[key], &items)
			}
		}
		if err != nil {
			return fmt.Errorf("GET %s: decoding the page: %w", next, err)
		}
		for _, item := range items {
			if err := each(item); err != nil {
				return err
			}
		}
		next = nextLink(headers.Get("Link"))
	}
	return nil
}

var linkNext = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func nextLink(header string) string {
	for part := range strings.SplitSeq(header, ",") {
		if match := linkNext.FindStringSubmatch(part); match != nil {
			return match[1]
		}
	}
	return ""
}

// GraphQL runs a query and decodes its data into out. A query reads, so it
// is sent again after a 5xx like a GET. A mutation goes through Mutate.
func (c *Client) GraphQL(ctx context.Context, query string, variables map[string]any, out any) error {
	return c.graphQL(ctx, query, variables, out, true)
}

// Mutate runs a mutation and decodes its data into out. GitHub may have
// applied a mutation it answered with a 5xx, so it is sent once, as a POST
// is. The caller says which it sends rather than the query's text, which a
// comment or a fragment can start.
func (c *Client) Mutate(ctx context.Context, mutation string, variables map[string]any, out any) error {
	return c.graphQL(ctx, mutation, variables, out, false)
}

// graphQL is GraphQL and Mutate; idempotent is as for request.
func (c *Client) graphQL(ctx context.Context, query string, variables map[string]any, out any, idempotent bool) error {
	var payload struct {
		Data   json.RawMessage `json:"data"`
		Errors json.RawMessage `json:"errors"`
	}
	_, err := c.request(ctx, http.MethodPost, "/graphql", map[string]any{"query": query, "variables": variables},
		&payload, idempotent)
	if err != nil {
		return err
	}
	if len(payload.Errors) > 0 && string(payload.Errors) != "null" {
		return &Error{Status: http.StatusOK, Method: http.MethodPost, Path: "/graphql", Body: string(payload.Errors)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(payload.Data, out); err != nil {
		return fmt.Errorf("decoding a GraphQL response: %w", err)
	}
	return nil
}

// Quote escapes a path segment, slashes included.
func Quote(value string) string { return url.PathEscape(value) }
