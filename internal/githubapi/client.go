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
	"time"
	"unicode/utf8"
)

// DefaultAPI is GitHub's REST API root.
const DefaultAPI = "https://api.github.com"

// graphQLPath is the GraphQL endpoint under GitHub's API root, and what a
// GraphQL request is called in logs and errors wherever it is sent.
const graphQLPath = "/graphql"

const (
	// apiVersion is the REST API version the payloads here were written
	// against, sent with every request so that GitHub answers in it.
	apiVersion = "2022-11-28"
	// restPage is the REST API's largest page.
	restPage = 100
	// defaultAttempts is how many times a request is made before its
	// failure is returned; the Client's comment says why no more.
	defaultAttempts = 3
	// errorBodyLimit is how many bytes of GitHub's answer an error quotes,
	// which keeps a log line readable.
	errorBodyLimit = 500
	// requestTimeout is how long one attempt may take, answer read. GitHub
	// ends a request itself after 10 seconds; the rest is for a slow
	// connection and a large page.
	requestTimeout = 60 * time.Second
	// firstBackoff is the wait before the second attempt at a request that
	// failed with a 5xx or a lost answer, and each later wait is twice the
	// one before: a transient GitHub error clears within seconds.
	firstBackoff = 2 * time.Second
	// longestWait is the longest wait a rate limit may ask for and be given.
	// One attempt may already hold the queue's single runner for
	// requestTimeout, and waiting out a rate limit is allowed to hold it no
	// longer than that. A rate limit asking for more fails the request, and
	// the next scheduled reconcile is the retry.
	longestWait = requestTimeout
)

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
	return fmt.Sprintf("%s %s -> %d: %s", e.Method, e.Path, e.Status, cut(e.Body, errorBodyLimit))
}

// cut is text's first limit bytes at most, ending on a whole character.
func cut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

// StatusOf is the HTTP status of a GitHub error, or 0.
func StatusOf(err error) int {
	if gh, ok := errors.AsType[*Error](err); ok {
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
// Transient failures (5xx, and a rate limit's 403/429 that says how long to
// wait) are retried: a 5xx after a backoff, a rate limit after the wait
// GitHub asked for. Three attempts: a transient GitHub error clears within
// seconds, and the next scheduled reconcile is the retry beyond that, so a
// longer loop would only hold the queue's single runner. For the same reason
// a rate limit that asks for longer than longestWait, or names no wait (for
// which GitHub's guidance is at least a minute, and longer each time), is not
// waited out here.
//
// A 5xx or a lost answer (a transport error, or the timeout) does not say
// whether GitHub applied the request, so only a request that applying twice
// leaves as applying once is sent again after one: every method but POST,
// a GraphQL query, and PostIdempotent. Any other POST, a mutation sent with
// Mutate among them, returns the error; the reconcile stops, and the next
// finds what the POST made by its marker or branch (docs/design.md,
// invariant 6). A rate limit refuses a request without applying
// it, so a POST it refused is sent again.
type Client struct {
	Token      string
	Repository string
	API        string
	// GraphQLURL is the GraphQL endpoint when it is not API + "/graphql":
	// GitHub Enterprise Server has REST under /api/v3 and GraphQL at
	// /api/graphql. Actions gives it in GITHUB_GRAPHQL_URL.
	GraphQLURL string
	HTTP       *http.Client
	Attempts   int
	// Sleep waits between attempts, returning early with an error when ctx
	// is done; tests replace it.
	Sleep func(ctx context.Context, wait time.Duration) error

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
		HTTP:       &http.Client{Timeout: requestTimeout},
		Attempts:   defaultAttempts,
		Sleep:      sleep,
	}
}

// sleep waits, or returns early with ctx's error when ctx is done: a
// cancelled run, or a watch past its deadline, does not sit out a wait.
func sleep(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("waiting to ask again: %w", context.Cause(ctx))
	case <-timer.C:
		return nil
	}
}

// wait sleeps before another attempt at a request.
func (c *Client) wait(ctx context.Context, method, path string, wait time.Duration) error {
	if err := c.Sleep(ctx, wait); err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	return nil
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
	target := c.target(path)
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("%s %s: encoding the body: %w", method, path, err)
		}
	}
	for attempt := 1; ; attempt++ {
		cached, haveCached := cachedAnswer{}, false
		if method == http.MethodGet {
			cached, haveCached = c.cachedFor(target)
		}
		response, raw, err := c.send(ctx, method, target, payload, cached.etag)
		if err != nil {
			// A lost answer: none came, or it ended before its body did.
			if idempotent && attempt < c.Attempts && ctx.Err() == nil {
				slog.Warn("request failed; retrying", "method", method, "path", path, "error", err)
				if err := c.wait(ctx, method, path, backoff(attempt)); err != nil {
					return nil, err
				}
				continue
			}
			return nil, fmt.Errorf("%s %s: %w", method, path, err)
		}
		c.noteRateLimit(response.Header)
		notModified := response.StatusCode == http.StatusNotModified && haveCached
		if notModified {
			raw, response.Header = cached.body, cached.headers
		} else if etag := response.Header.Get("ETag"); method == http.MethodGet && response.StatusCode == http.StatusOK && etag != "" {
			c.cache(target, cachedAnswer{etag: etag, headers: response.Header, body: raw})
		}
		if response.StatusCode >= 300 && !notModified {
			failure := &Error{Status: response.StatusCode, Method: method, Path: path, Body: string(raw),
				RateLimited: rateLimited(response.StatusCode, response.Header, raw)}
			wait, retry := retryIn(failure, response.Header, idempotent, attempt)
			if !retry || attempt >= c.Attempts {
				return response.Header, failure
			}
			slog.Warn("GitHub refused a request; retrying", "method", method, "path", path,
				"status", response.StatusCode, "wait", wait)
			if err := c.wait(ctx, method, path, wait); err != nil {
				return response.Header, err
			}
			continue
		}
		if out != nil && len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, out); err != nil {
				return response.Header, fmt.Errorf("%s %s: decoding the answer: %w", method, path, err)
			}
		}
		return response.Header, nil
	}
}

// target is the URL of a path: under the API root, unless it is a whole URL
// already (a next page's link) or the GraphQL endpoint set apart.
func (c *Client) target(path string) string {
	switch {
	case path == graphQLPath && c.GraphQLURL != "":
		return c.GraphQLURL
	case strings.HasPrefix(path, "http"):
		return path
	}
	return c.API + path
}

// send makes one attempt at a request and reads its whole answer, asking
// with If-None-Match when etag is set. The answer's body is in the bytes
// returned, and closed.
func (c *Client) send(ctx context.Context, method, target string, payload []byte, etag string) (*http.Response, []byte, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, nil, fmt.Errorf("building the request: %w", err)
	}
	request.Header.Set("Authorization", "Bearer "+c.Token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", apiVersion)
	request.Header.Set("User-Agent", "merge-queue")
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}
	response, err := c.HTTP.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("sending the request: %w", err)
	}
	raw, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("reading the response: %w", err)
	}
	return response, raw, nil
}

// retryIn says whether a refused request is sent again, and after how long.
// A rate limit did not apply the request, so any request is sent again after
// the wait GitHub asked for, when it asked for one the queue will wait. A 5xx
// may have applied it, so only an idempotent request is.
func retryIn(failure *Error, headers http.Header, idempotent bool, attempt int) (time.Duration, bool) {
	switch {
	case failure.RateLimited:
		asked := retryAfter(headers)
		return asked, asked > 0 && asked <= longestWait
	case failure.Status >= http.StatusInternalServerError:
		return backoff(attempt), idempotent
	}
	return 0, false
}

// retryAfter is the wait a Retry-After header asks for in seconds, or 0 when
// it asks for none.
func retryAfter(headers http.Header) time.Duration {
	seconds, err := strconv.Atoi(headers.Get("Retry-After"))
	if err != nil || seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// backoff is the wait after a failed attempt, counted from 1: firstBackoff,
// then twice the wait before.
func backoff(attempt int) time.Duration { return firstBackoff << (attempt - 1) }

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
	next := fmt.Sprintf("%s%sper_page=%d", path, separator, restPage)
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
	_, err := c.request(ctx, http.MethodPost, graphQLPath, map[string]any{"query": query, "variables": variables},
		&payload, idempotent)
	if err != nil {
		return err
	}
	if len(payload.Errors) > 0 && string(payload.Errors) != "null" {
		return &Error{Status: http.StatusOK, Method: http.MethodPost, Path: graphQLPath, Body: string(payload.Errors)}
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
