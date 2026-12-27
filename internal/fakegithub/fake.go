// Package fakegithub is an in-memory GitHub for tests: the REST and GraphQL
// endpoints the queue calls, served by httptest, with refs, commits and the
// state file kept in a real bare git repository.
//
// It enforces what GitHub enforces where the queue relies on it: a ref
// update is a fast-forward unless forced, branch protection refuses a base
// update whose required checks have not passed, the contents API refuses a
// write based on a stale blob, a pull request whose head the base comes to
// contain is marked merged, a workflow run with a job still going is not
// rerun, and lists and status check rollups come a page at a time, newest
// pull request or issue first.
package fakegithub

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// Repository is the fake's repository name.
const Repository = "o/r"

// ActionsApp is the app id GitHub Actions check runs carry.
const ActionsApp = 15368

// PullRequest is a pull request.
type PullRequest struct {
	Number    int
	State     string // OPEN, CLOSED or MERGED
	Draft     bool
	Base      string
	HeadRef   string
	HeadRepo  string
	Head      string
	Title     string
	Body      string
	Author    string
	Labels    []string
	AutoMerge bool
	// Batch marks a pull request the queue opened for a batch.
	Batch bool
	// Issue marks an issue, which GitHub numbers with the pull requests:
	// it has labels, comments and a title, and no branches.
	Issue bool
	// RollupCommit, when set, is the commit GraphQL reports as the pull
	// request's last, with that commit's checks: GitHub's GraphQL can lag a
	// push that has already moved the head.
	RollupCommit string
}

// CheckRun is one check run on a commit.
type CheckRun struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion,omitempty"`
	DetailsURL  string `json:"details_url"`
	StartedAt   string `json:"started_at"`
	CompletedAt string `json:"completed_at,omitempty"`
	App         struct {
		ID int64 `json:"id"`
	} `json:"app"`
	// WorkflowRun is the Actions run the check belongs to.
	WorkflowRun int64 `json:"-"`
}

// Status is one commit status.
type Status struct {
	ID          int64  `json:"id"`
	Context     string `json:"context"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url"`
	UpdatedAt   string `json:"updated_at"`
}

// Comment is an issue comment.
type Comment struct {
	ID          int64  `json:"id"`
	Body        string `json:"body"`
	PullRequest int    `json:"-"`
}

// Call is one request the fake answered.
type Call struct {
	Method string
	Path   string
	Body   string
	// Mutation is whether a GraphQL call's operation is a mutation. It is
	// read from the operation, not searched for in the body: a label named
	// "mutation-tested" in the variables does not make a query a write.
	Mutation bool
}

// Write reports whether the call changes something.
func (c Call) Write() bool {
	query := c.Method == http.MethodPost && c.Path == graphqlPath && !c.Mutation
	return c.Method != http.MethodGet && !query
}

// graphqlPath is where GitHub serves GraphQL, queries and mutations alike.
const graphqlPath = "/graphql"

// isMutation reports whether a GraphQL request body's operation is a
// mutation.
func isMutation(body []byte) bool {
	var request struct {
		Query string `json:"query"`
	}
	if json.Unmarshal(body, &request) != nil {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(request.Query), "mutation")
}

func (c Call) String() string { return c.Method + " " + c.Path }

// Failure is how Fault fails a request. The zero Failure serves it.
type Failure struct {
	// Status is answered in place of the request's own answer.
	Status int
	// Applied serves the request before answering Status: GitHub applied
	// the write, and its answer was lost to a 5xx or the client's timeout.
	Applied bool
}

// Fake is the fake GitHub.
type Fake struct {
	t    testing.TB
	mu   sync.Mutex
	Bare string
	// Server serves the API; its URL is the API root.
	Server *httptest.Server

	PullRequests map[int]*PullRequest
	Checks       map[string][]*CheckRun
	Statuses     map[string][]*Status
	Comments     []*Comment
	Labels       map[string]bool
	Reactions    []string
	// Permissions are collaborators' permissions on the repository, by login;
	// anyone else is not a collaborator.
	Permissions map[string]string
	// CustomRoles are the names of collaborators' custom organisation roles,
	// by login, each built on the role in Permissions.
	CustomRoles map[string]string
	// Dispatches lists the workflows dispatched, as "file@ref".
	Dispatches []string
	// Reruns lists the workflow runs whose failed jobs were rerun.
	Reruns []int64
	// LateReruns: a rerun is accepted, but its new attempt's checks only
	// appear on ShowReruns, as GitHub shows them a little after it answers.
	// Until then the workflow run is going, as GitHub shows a run it
	// accepted a rerun of.
	LateReruns    bool
	unshownReruns []int64
	// RefusedReruns lists the workflow runs whose rerun GitHub refused,
	// as it does a run still going.
	RefusedReruns []int64
	// Cancelled lists the workflow runs cancelled.
	Cancelled []int64
	// FilesServed is the changed files last served for each pull request:
	// what the queue last knew it to change.
	FilesServed map[int][]string
	// Protection lists the required checks classic branch protection
	// reports for the base, or nil for an unprotected base.
	Protection []string
	// Rules lists required checks from rulesets.
	Rules []string
	// ProtectionReadable: the protection endpoint answers (it needs admin).
	ProtectionReadable bool
	// WorkflowJobs is the jobs in each workflow's latest successful run on
	// the base; a workflow not listed has no checkRun.
	WorkflowJobs map[string]int
	// PageSize is the largest page a list or a status check rollup returns,
	// below what GitHub allows, so reading past the first page is tested.
	PageSize int
	// Fault, when set, is asked before each request how it fails.
	Fault func(call Call, index int) Failure
	// OnWrite is called after each write succeeds.
	OnWrite func(call Call)

	// Landings is every commit the base was moved to through the API, in
	// order.
	Landings []string

	// RateLimit, when set, is the hourly limit every answer reports in its
	// X-RateLimit headers, with RateLimitRemaining requests left.
	RateLimit, RateLimitRemaining int

	// RefusedTokens answers every request made with a token with a status,
	// as GitHub answers an expired token (401) or one without access (403).
	RefusedTokens map[string]int

	// Setup is the repository's settings, as `init` and `doctor` read them.
	Setup Setup

	Calls  []Call
	nextID int64

	ancestry map[string]bool
	commits  map[string]bool
	clock    int
}

// New starts a fake GitHub over the bare repository at bare.
func New(t testing.TB, bare string) *Fake {
	f := &Fake{
		t:                  t,
		Bare:               bare,
		PullRequests:       map[int]*PullRequest{},
		Permissions:        map[string]string{},
		CustomRoles:        map[string]string{},
		FilesServed:        map[int][]string{},
		Checks:             map[string][]*CheckRun{},
		Statuses:           map[string][]*Status{},
		Labels:             map[string]bool{},
		WorkflowJobs:       map[string]int{},
		ProtectionReadable: true,
		PageSize:           100,
		nextID:             1000,
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Server.Close)
	return f
}

// URL is the API root.
func (f *Fake) URL() string { return f.Server.URL }

func (f *Fake) id() int64 { f.nextID++; return f.nextID }

// epoch is when the fake's clock starts. The date means nothing; the
// clock only has to give each check a later time than the one before.
var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// firstCreatedNumber is the least number the fake gives a pull request or
// issue created through the API (a batch pull request, the dashboard
// issue). Tests number the pull requests they add by hand, counting from 1
// as they go; GitHub would have counted the queue's in between, and a test
// that did not would replace a batch pull request with its own next one,
// leaving that batch untested. Starting the API's numbers far above any a
// test counts to keeps the two apart.
const firstCreatedNumber = 1000

// nextNumber is the number of the next pull request or issue created
// through the API.
func (f *Fake) nextNumber() int {
	number := firstCreatedNumber
	for existing := range f.PullRequests {
		number = max(number, existing+1)
	}
	return number
}

// tick moves the clock on a second and returns the time as GitHub writes
// one. The queue orders checks by comparing these strings, so they must
// stay real times however long a world lives.
func (f *Fake) tick() string {
	f.clock++
	return epoch.Add(time.Duration(f.clock) * time.Second).Format(time.RFC3339)
}

// git runs git in the bare repository.
func (f *Fake) git(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = f.Bare
	output, err := cmd.Output()
	if err != nil {
		var stderr string
		if exit, ok := err.(*exec.ExitError); ok { //nolint:errorlint // exec returns it unwrapped
			stderr = string(exit.Stderr)
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr)
	}
	return strings.TrimSpace(string(output)), nil
}

func (f *Fake) gitInput(input string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = f.Bare
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=GitHub", "GIT_AUTHOR_EMAIL=noreply@github.com",
		"GIT_COMMITTER_NAME=GitHub", "GIT_COMMITTER_EMAIL=noreply@github.com")
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(output)), nil
}

// Ref is what a branch points at, or "".
func (f *Fake) Ref(branch string) string {
	return testutil.ReadRef(f.Bare, "refs/heads/"+branch)
}

// isAncestor and hasCommit remember their answers: commits never change, so
// neither does whether one descends from another or exists once it does.
func (f *Fake) isAncestor(ancestor, descendant string) bool {
	key := ancestor + ".." + descendant
	if known, ok := f.ancestry[key]; ok {
		return known
	}
	_, err := f.git("merge-base", "--is-ancestor", ancestor, descendant)
	if f.ancestry == nil {
		f.ancestry = map[string]bool{}
	}
	f.ancestry[key] = err == nil
	return err == nil
}

func (f *Fake) hasCommit(sha string) bool {
	if f.commits[sha] {
		return true
	}
	_, err := f.git("cat-file", "-e", sha+"^{commit}")
	if err == nil {
		if f.commits == nil {
			f.commits = map[string]bool{}
		}
		f.commits[sha] = true
	}
	return err == nil
}

// AddPullRequest registers a pull request whose head is already at refs/pull/N/head.
func (f *Fake) AddPullRequest(pullRequest *PullRequest) *PullRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pullRequest.State == "" {
		pullRequest.State = "OPEN"
	}
	if pullRequest.Base == "" {
		pullRequest.Base = "main"
	}
	if pullRequest.HeadRef == "" {
		pullRequest.HeadRef = fmt.Sprintf("feature-%d", pullRequest.Number)
	}
	if pullRequest.HeadRepo == "" {
		pullRequest.HeadRepo = Repository
	}
	if pullRequest.Title == "" {
		pullRequest.Title = fmt.Sprintf("Change %d", pullRequest.Number)
	}
	if pullRequest.Author == "" {
		pullRequest.Author = "someone"
	}
	if pullRequest.Head == "" {
		pullRequest.Head = testutil.ReadRef(f.Bare, fmt.Sprintf("refs/pull/%d/head", pullRequest.Number))
	}
	if pullRequest.HeadRepo == Repository {
		_, _ = f.git("update-ref", "refs/heads/"+pullRequest.HeadRef, pullRequest.Head)
	}
	if existing := f.PullRequests[pullRequest.Number]; existing != nil && existing.Batch {
		// Replacing a batch pull request silently leaves its batch
		// untested, and the test tests less than it says.
		f.t.Fatalf("pull request #%d is the batch pull request of %s: number the new one below %d", pullRequest.Number,
			existing.HeadRef, firstCreatedNumber)
	}
	f.PullRequests[pullRequest.Number] = pullRequest
	return pullRequest
}

// SetCheck records a check run on a commit: state is "pending", or a
// conclusion such as "success", "failure" or "cancelled". A later call for
// the same name is a rerun, and supersedes the earlier one.
func (f *Fake) SetCheck(sha, name, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCheck(sha, name, state, f.id())
}

// SetJob records a check run on a commit as SetCheck does, as a job of an
// existing workflow run.
func (f *Fake) SetJob(sha, name, state string, workflowRun int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCheck(sha, name, state, workflowRun)
}

func (f *Fake) setCheck(sha, name, state string, workflowRun int64) {
	checkRun := &CheckRun{ID: f.id(), Name: name, WorkflowRun: workflowRun}
	checkRun.DetailsURL = fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", Repository, checkRun.WorkflowRun, checkRun.ID)
	checkRun.App.ID = ActionsApp
	checkRun.StartedAt = f.tick()
	if state == "pending" {
		checkRun.Status = "in_progress"
	} else {
		checkRun.Status, checkRun.Conclusion, checkRun.CompletedAt = "completed", state, f.tick()
	}
	f.Checks[sha] = append(f.Checks[sha], checkRun)
}

// SetStatus records a commit status on a commit, as a service outside
// Actions reports one: state is "pending", "success", "failure" or "error".
func (f *Fake) SetStatus(sha, context, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Statuses[sha] = append(f.Statuses[sha], &Status{ID: f.id(), Context: context, State: state, UpdatedAt: f.tick()})
}

// Pass records a passing run of each check on a commit.
func (f *Fake) Pass(sha string, names ...string) {
	for _, name := range names {
		f.SetCheck(sha, name, "success")
	}
}

// Comment is the queue's comment on a pull request, or "".
func (f *Fake) Comment(number int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, comment := range f.Comments {
		if comment.PullRequest == number && strings.Contains(comment.Body, "<!-- merge-queue-status -->") {
			return comment.Body
		}
	}
	return ""
}

// CommentsOn is every comment on a pull request.
func (f *Fake) CommentsOn(number int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, comment := range f.Comments {
		if comment.PullRequest == number {
			out = append(out, comment.Body)
		}
	}
	return out
}

// BatchPullRequest is the open pull request from a branch, or nil.
func (f *Fake) BatchPullRequest(branch string) *PullRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, pullRequest := range f.PullRequests {
		if pullRequest.HeadRef == branch && pullRequest.State == "OPEN" {
			return pullRequest
		}
	}
	return nil
}

// Writes is every write made, as "METHOD path".
func (f *Fake) Writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, call := range f.Calls {
		if call.Write() {
			out = append(out, call.String())
		}
	}
	return out
}

// StatusOf is the newest merge-queue commit status on a commit, or nil.
func (f *Fake) StatusOf(sha string) *Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	var found *Status
	for _, status := range f.Statuses[sha] {
		if status.Context == domain.CommitStatusContext {
			found = status
		}
	}
	return found
}

// serving -------------------------------------------------------------------

type answer struct {
	status int
	body   any
	link   string
}

func ok(body any) answer      { return answer{status: 200, body: body} }
func created(body any) answer { return answer{status: 201, body: body} }
func fail(status int) answer {
	return answer{status: status, body: map[string]string{"message": http.StatusText(status)}}
}
func failed(status int, message string) answer {
	return answer{status: status, body: map[string]string{"message": message}}
}

// followPushes moves each open batch pull request's head to its branch, as
// GitHub does when a branch is pushed to: pushes reach the fake through git,
// not its API. The caller holds f.mu.
func (f *Fake) followPushes() {
	for _, pullRequest := range f.PullRequests {
		if !pullRequest.Batch || pullRequest.State != "OPEN" {
			continue
		}
		if head := f.Ref(pullRequest.HeadRef); head != "" {
			pullRequest.Head = head
		}
	}
}

// FollowPushes moves each open batch pull request's head to its branch.
func (f *Fake) FollowPushes() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.followPushes()
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	path := r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	call := Call{Method: r.Method, Path: path, Body: string(data)}
	call.Mutation = r.Method == http.MethodPost && path == graphqlPath && isMutation(data)
	f.mu.Lock()
	index := len(f.Calls)
	f.Calls = append(f.Calls, call)
	fault := f.Fault
	if f.RateLimit > 0 {
		w.Header().Set("X-RateLimit-Limit", strconv.Itoa(f.RateLimit))
		w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(f.RateLimitRemaining))
	}
	f.mu.Unlock()
	if r.Header.Get("Authorization") == "" {
		f.write(w, fail(401))
		return
	}
	f.mu.Lock()
	refused := f.RefusedTokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	f.mu.Unlock()
	if refused != 0 {
		f.write(w, failed(refused, "Bad credentials"))
		return
	}
	var failure Failure
	if fault != nil {
		failure = fault(call, index)
	}
	if failure.Status != 0 && !failure.Applied {
		f.write(w, failed(failure.Status, "injected failure"))
		return
	}
	f.mu.Lock()
	f.followPushes()
	result := f.route(r, data)
	onWrite := f.OnWrite
	f.mu.Unlock()
	if onWrite != nil && call.Write() && result.status < 300 {
		onWrite(call)
	}
	if failure.Status != 0 {
		result = failed(failure.Status, "injected failure after the request was applied")
	}
	f.write(w, result)
}

func (f *Fake) write(w http.ResponseWriter, a answer) {
	if a.link != "" {
		w.Header().Set("Link", a.link)
	}
	w.Header().Set("Content-Type", "application/json")
	if a.status == http.StatusNoContent {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(a.status)
	_ = json.NewEncoder(w).Encode(a.body)
}

type route struct {
	method  string
	pattern *regexp.Regexp
	handle  func(f *Fake, match []string, query url.Values, body []byte) answer
}

func r(method, pattern string, handle func(*Fake, []string, url.Values, []byte) answer) route {
	return route{method, regexp.MustCompile("^/repos/" + Repository + pattern + "$"), handle}
}

var routes = []route{
	r("GET", `/branches/([^/]+)/protection/required_status_checks`, (*Fake).getProtection),
	r("GET", `/branches/([^/]+)`, (*Fake).getBranch),
	r("GET", `/rules/branches/([^/]+)`, (*Fake).getRules),
	r("GET", `/git/ref/heads/(.+)`, (*Fake).getRef),
	r("GET", `/git/matching-refs/heads/(.*)`, (*Fake).matchingRefs),
	r("PATCH", `/git/refs/heads/(.+)`, (*Fake).updateRef),
	r("DELETE", `/git/refs/heads/(.+)`, (*Fake).deleteRef),
	r("POST", `/git/refs`, (*Fake).createRef),
	r("POST", `/git/trees`, (*Fake).createTree),
	r("POST", `/git/commits`, (*Fake).createCommit),
	r("GET", `/compare/([0-9a-f]+)\.\.\.([0-9a-f]+)`, (*Fake).compare),
	r("GET", `/contents/(.+)`, (*Fake).getContents),
	r("PUT", `/contents/(.+)`, (*Fake).putContents),
	r("GET", `/commits/([0-9a-f]+)/check-runs`, (*Fake).checkRuns),
	r("GET", `/commits/([0-9a-f]+)/status`, (*Fake).combinedStatus),
	r("POST", `/statuses/([0-9a-f]+)`, (*Fake).postStatus),
	r("GET", `/labels`, (*Fake).listLabels),
	r("GET", `/labels/(.+)`, (*Fake).getLabel),
	r("POST", `/labels`, (*Fake).createLabel),
	r("POST", `/issues/(\d+)/labels`, (*Fake).addLabels),
	r("DELETE", `/issues/(\d+)/labels/(.+)`, (*Fake).removeLabel),
	r("GET", `/issues/(\d+)/comments`, (*Fake).listComments),
	r("GET", `/issues`, (*Fake).listIssues),
	r("POST", `/issues`, (*Fake).createIssue),
	r("PATCH", `/issues/(\d+)`, (*Fake).updateIssue),
	r("GET", `/issues/(\d+)`, (*Fake).getIssue),
	r("GET", `/collaborators/([^/]+)/permission`, (*Fake).getPermission),
	r("POST", `/issues/(\d+)/comments`, (*Fake).createComment),
	r("PATCH", `/issues/comments/(\d+)`, (*Fake).editComment),
	r("DELETE", `/issues/comments/(\d+)`, (*Fake).deleteComment),
	r("POST", `/issues/comments/(\d+)/reactions`, (*Fake).react),
	r("GET", `/pulls`, (*Fake).listPulls),
	r("POST", `/pulls`, (*Fake).createPull),
	r("PATCH", `/pulls/(\d+)`, (*Fake).updatePull),
	r("GET", `/pulls/(\d+)/files`, (*Fake).pullFiles),
	r("POST", `/actions/workflows/([^/]+)/dispatches`, (*Fake).dispatch),
	r("GET", `/actions/workflows/([^/]+)/runs`, (*Fake).workflowRuns),
	r("GET", `/actions/runs/(\d+)/jobs`, (*Fake).jobs),
	r("POST", `/actions/runs/(\d+)/rerun-failed-jobs`, (*Fake).rerunFailedJobs),
	r("GET", `/actions/runs/(\d+)`, (*Fake).getWorkflowRun),
	r("GET", `/actions/runs`, (*Fake).workflowRunsOn),
	r("POST", `/actions/runs/(\d+)/cancel`, (*Fake).cancelWorkflowRun),
}

func (f *Fake) route(request *http.Request, body []byte) answer {
	if request.URL.Path == graphqlPath && request.Method == http.MethodPost {
		return f.graphql(body)
	}
	for _, route := range routes {
		if route.method != request.Method {
			continue
		}
		match := route.pattern.FindStringSubmatch(request.URL.EscapedPath())
		if match == nil {
			continue
		}
		for i := range match {
			match[i], _ = url.PathUnescape(match[i])
		}
		return route.handle(f, match, request.URL.Query(), body)
	}
	f.t.Errorf("fake GitHub has no route for %s %s", request.Method, request.URL)
	return fail(404)
}

// defaultPerPage is the page GitHub answers a list request with no per_page.
const defaultPerPage = 30

// paginate answers one page of items, linking the next.
func (f *Fake) paginate(path string, query url.Values, items []any) answer {
	size := defaultPerPage
	if requested, err := strconv.Atoi(query.Get("per_page")); err == nil {
		size = requested
	}
	size = min(size, f.PageSize)
	pageNumber := max(1, atoi(query.Get("page")))
	start := min(len(items), (pageNumber-1)*size)
	end := min(len(items), start+size)
	a := ok(items[start:end])
	if end < len(items) {
		next := maps.Clone(query)
		next.Set("page", strconv.Itoa(pageNumber+1))
		a.link = fmt.Sprintf(`<%s%s?%s>; rel="next"`, f.Server.URL, path, next.Encode())
	}
	return a
}

func atoi(text string) int { n, _ := strconv.Atoi(text); return n }

func decode(body []byte, into any) {
	_ = json.Unmarshal(body, into)
}

// protection -----------------------------------------------------------------

func (f *Fake) getProtection(match []string, _ url.Values, _ []byte) answer {
	if match[1] != "main" || f.Protection == nil {
		return fail(404)
	}
	if !f.ProtectionReadable {
		return fail(403)
	}
	return ok(map[string]any{"contexts": f.Protection})
}

func (f *Fake) getBranch(match []string, _ url.Values, _ []byte) answer {
	sha := f.Ref(match[1])
	if sha == "" {
		return fail(404)
	}
	payload := map[string]any{"name": match[1], "commit": map[string]string{"sha": sha}}
	if match[1] == "main" && f.Protection != nil {
		payload["protected"] = true
		payload["protection"] = map[string]any{"required_status_checks": map[string]any{"contexts": f.Protection}}
	}
	return ok(payload)
}

func (f *Fake) getRules(match []string, _ url.Values, _ []byte) answer {
	if match[1] != "main" || len(f.Rules) == 0 {
		return ok([]any{})
	}
	var checks []map[string]any
	for _, name := range f.Rules {
		checks = append(checks, map[string]any{"context": name})
	}
	return ok([]any{map[string]any{"type": "required_status_checks",
		"parameters": map[string]any{"required_status_checks": checks}}})
}

// required is every check the base requires.
func (f *Fake) required() []string {
	return slices.Concat(f.Protection, f.Rules)
}

// Passed reports whether the newest run of each named check on sha passed.
func (f *Fake) Passed(sha string, names ...string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.passedLocked(sha, names)
}

// passed reports whether every required check's newest run on sha passed.
func (f *Fake) passed(sha string) bool { return f.passedLocked(sha, f.required()) }

// passedLocked: a check run or, with none of that name, a commit status
// satisfies a required check, as protection counts either.
func (f *Fake) passedLocked(sha string, names []string) bool {
	for _, name := range names {
		var newest *CheckRun
		for _, checkRun := range f.Checks[sha] {
			if checkRun.Name == name {
				newest = checkRun
			}
		}
		if newest != nil {
			if newest.Conclusion != "success" {
				return false
			}
			continue
		}
		var status *Status
		for _, each := range f.Statuses[sha] {
			if each.Context == name {
				status = each
			}
		}
		if status == nil || status.State != "success" {
			return false
		}
	}
	return true
}

// refs -------------------------------------------------------------------------

func (f *Fake) getRef(match []string, _ url.Values, _ []byte) answer {
	sha := f.Ref(match[1])
	if sha == "" {
		return fail(404)
	}
	return ok(map[string]any{"ref": "refs/heads/" + match[1], "object": map[string]string{"sha": sha, "type": "commit"}})
}

func (f *Fake) matchingRefs(match []string, query url.Values, _ []byte) answer {
	// GitHub matches a prefix of the name; for-each-ref matches whole path
	// components, so list every branch and filter.
	output, _ := f.git("for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/")
	var items []any
	for line := range strings.SplitSeq(output, "\n") {
		if name, sha, found := strings.Cut(line, " "); found && strings.HasPrefix(name, "refs/heads/"+match[1]) {
			items = append(items, map[string]any{"ref": name, "object": map[string]string{"sha": sha}})
		}
	}
	return f.paginate("/repos/"+Repository+"/git/matching-refs/heads/"+match[1], query, items)
}

func (f *Fake) updateRef(match []string, _ url.Values, body []byte) answer {
	var request struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	decode(body, &request)
	branch := match[1]
	current := f.Ref(branch)
	if current == "" {
		return failed(422, "Reference does not exist")
	}
	if !f.hasCommit(request.SHA) {
		return failed(422, "Object does not exist")
	}
	if !request.Force && !f.isAncestor(current, request.SHA) {
		return failed(422, "Update is not a fast forward")
	}
	if branch == "main" && len(f.required()) > 0 && !f.passed(request.SHA) {
		return failed(422, "Required status checks have not passed")
	}
	if _, err := f.git("update-ref", "refs/heads/"+branch, request.SHA, current); err != nil {
		return failed(422, err.Error())
	}
	if branch == "main" {
		f.Landings = append(f.Landings, request.SHA)
		f.markMerged(request.SHA)
	}
	return ok(map[string]any{"ref": "refs/heads/" + branch, "object": map[string]string{"sha": request.SHA}})
}

// markMerged marks merged every open pull request into the base whose head
// the base now contains, as GitHub does on a push.
func (f *Fake) markMerged(main string) {
	for _, pullRequest := range f.PullRequests {
		if pullRequest.State == "OPEN" && pullRequest.Base == "main" && pullRequest.Head != "" && f.isAncestor(pullRequest.Head, main) {
			pullRequest.State = "MERGED"
		}
	}
}

// Push moves a branch outside the queue (a person pushing), with no checks.
func (f *Fake) Push(branch, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.git("update-ref", "refs/heads/"+branch, sha); err != nil {
		f.t.Fatal(err)
	}
	if branch == "main" {
		f.markMerged(sha)
	}
}

func (f *Fake) deleteRef(match []string, _ url.Values, _ []byte) answer {
	if f.Ref(match[1]) == "" {
		return failed(422, "Reference does not exist")
	}
	if _, err := f.git("update-ref", "-d", "refs/heads/"+match[1]); err != nil {
		return failed(422, err.Error())
	}
	// Deleting a pull request's head branch closes it, and so does deleting
	// its base branch.
	for _, pullRequest := range f.PullRequests {
		if pullRequest.State == "OPEN" && (pullRequest.Base == match[1] ||
			pullRequest.HeadRef == match[1] && pullRequest.HeadRepo == Repository) {
			pullRequest.State = "CLOSED"
		}
	}
	return answer{status: 204}
}

func (f *Fake) createRef(_ []string, _ url.Values, body []byte) answer {
	var request struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	decode(body, &request)
	if testutil.ReadRef(f.Bare, request.Ref) != "" {
		return failed(422, "Reference already exists")
	}
	if _, err := f.git("update-ref", request.Ref, request.SHA); err != nil {
		return failed(422, err.Error())
	}
	return created(map[string]any{"ref": request.Ref, "object": map[string]string{"sha": request.SHA}})
}

func (f *Fake) createTree(_ []string, _ url.Values, body []byte) answer {
	var request struct {
		Tree []struct {
			Path    string `json:"path"`
			Mode    string `json:"mode"`
			Content string `json:"content"`
		} `json:"tree"`
	}
	decode(body, &request)
	var lines []string
	for _, item := range request.Tree {
		blob, err := f.gitInput(item.Content, "hash-object", "-w", "--stdin")
		if err != nil {
			return failed(422, err.Error())
		}
		lines = append(lines, fmt.Sprintf("%s blob %s\t%s", item.Mode, blob, item.Path))
	}
	tree, err := f.gitInput(strings.Join(lines, "\n")+"\n", "mktree")
	if err != nil {
		return failed(422, err.Error())
	}
	return created(map[string]string{"sha": tree})
}

func (f *Fake) createCommit(_ []string, _ url.Values, body []byte) answer {
	var request struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	decode(body, &request)
	args := []string{"commit-tree", request.Tree}
	for _, parent := range request.Parents {
		args = append(args, "-p", parent)
	}
	commit, err := f.gitInput(request.Message, args...)
	if err != nil {
		return failed(422, err.Error())
	}
	return created(map[string]string{"sha": commit})
}

func (f *Fake) compare(match []string, _ url.Values, _ []byte) answer {
	base, head := match[1], match[2]
	if !f.hasCommit(base) || !f.hasCommit(head) {
		return fail(404)
	}
	status := "diverged"
	switch {
	case base == head:
		status = "identical"
	case f.isAncestor(base, head):
		status = "ahead"
	case f.isAncestor(head, base):
		status = "behind"
	}
	return ok(map[string]string{"status": status})
}

// contents ---------------------------------------------------------------------

func (f *Fake) getContents(match []string, query url.Values, _ []byte) answer {
	ref := query.Get("ref")
	blob, err := f.git("rev-parse", "--verify", "--quiet", "refs/heads/"+ref+":"+match[1])
	if err != nil {
		return fail(404)
	}
	content, err := f.git("cat-file", "blob", blob)
	if err != nil {
		return fail(404)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(content + "\n"))
	// GitHub wraps the content at 60 characters.
	var wrapped strings.Builder
	for i := 0; i < len(encoded); i += 60 {
		wrapped.WriteString(encoded[i:min(len(encoded), i+60)])
		wrapped.WriteString("\n")
	}
	return ok(map[string]string{"sha": blob, "content": wrapped.String(), "encoding": "base64"})
}

func (f *Fake) putContents(match []string, _ url.Values, body []byte) answer {
	var request struct {
		Message string `json:"message"`
		Content string `json:"content"`
		SHA     string `json:"sha"`
		Branch  string `json:"branch"`
	}
	decode(body, &request)
	head := f.Ref(request.Branch)
	if head == "" {
		return fail(404)
	}
	current, _ := f.git("rev-parse", "--verify", "--quiet", head+":"+match[1])
	if current != "" && request.SHA == "" {
		return failed(422, `"sha" wasn't supplied.`)
	}
	if current != request.SHA {
		return failed(409, fmt.Sprintf("%s does not match %s", match[1], request.SHA))
	}
	content, err := base64.StdEncoding.DecodeString(request.Content)
	if err != nil {
		return failed(422, "content is not base64")
	}
	blob, err := f.gitInput(string(content), "hash-object", "-w", "--stdin")
	if err != nil {
		return failed(422, err.Error())
	}
	tree, err := f.gitInput(fmt.Sprintf("100644 blob %s\t%s\n", blob, match[1]), "mktree")
	if err != nil {
		return failed(422, err.Error())
	}
	commit, err := f.gitInput(request.Message, "commit-tree", tree, "-p", head)
	if err != nil {
		return failed(422, err.Error())
	}
	if _, err := f.git("update-ref", "refs/heads/"+request.Branch, commit, head); err != nil {
		return failed(409, err.Error())
	}
	return ok(map[string]any{"content": map[string]string{"sha": blob}, "commit": map[string]string{"sha": commit}})
}

// StateFile is the state file's text on the state branch, or "".
func (f *Fake) StateFile() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	content, err := f.git("show", "refs/heads/merge-queue/state:state.json")
	if err != nil {
		return ""
	}
	return content
}

// checks and statuses -----------------------------------------------------------

func (f *Fake) checkRuns(match []string, query url.Values, _ []byte) answer {
	var items []any
	for _, checkRun := range f.Checks[match[1]] {
		items = append(items, checkRun)
	}
	a := f.paginate("/repos/"+Repository+"/commits/"+match[1]+"/check-runs", query, items)
	a.body = map[string]any{"total_count": len(items), "check_runs": a.body}
	return a
}

// combinedStatus answers the newest status of each context, a page at a
// time.
func (f *Fake) combinedStatus(match []string, query url.Values, _ []byte) answer {
	latest := map[string]*Status{}
	for _, status := range f.Statuses[match[1]] {
		latest[status.Context] = status
	}
	var items []any
	for _, name := range slices.Sorted(maps.Keys(latest)) {
		items = append(items, latest[name])
	}
	a := f.paginate("/repos/"+Repository+"/commits/"+match[1]+"/status", query, items)
	a.body = map[string]any{"total_count": len(items), "statuses": a.body}
	return a
}

func (f *Fake) postStatus(match []string, _ url.Values, body []byte) answer {
	status := &Status{ID: f.id(), UpdatedAt: f.tick()}
	decode(body, status)
	f.Statuses[match[1]] = append(f.Statuses[match[1]], status)
	return created(status)
}

// labels and comments -------------------------------------------------------------

// carries reports whether labels hold name. GitHub matches label names
// without regard to case, and so does the fake.
func carries(labels []string, name string) bool {
	return slices.ContainsFunc(labels, func(label string) bool { return strings.EqualFold(label, name) })
}

func (f *Fake) listLabels(_ []string, query url.Values, _ []byte) answer {
	var items []any
	for _, name := range slices.Sorted(maps.Keys(f.Labels)) {
		items = append(items, map[string]string{"name": name})
	}
	return f.paginate("/repos/"+Repository+"/labels", query, items)
}

func (f *Fake) getLabel(match []string, _ url.Values, _ []byte) answer {
	if !carries(slices.Collect(maps.Keys(f.Labels)), match[1]) {
		return fail(404)
	}
	return ok(map[string]string{"name": match[1]})
}

func (f *Fake) createLabel(_ []string, _ url.Values, body []byte) answer {
	var request struct {
		Name string `json:"name"`
	}
	decode(body, &request)
	if carries(slices.Collect(maps.Keys(f.Labels)), request.Name) {
		return failed(422, "already_exists")
	}
	f.Labels[request.Name] = true
	return created(request)
}

func (f *Fake) addLabels(match []string, _ url.Values, body []byte) answer {
	pullRequest := f.PullRequests[atoi(match[1])]
	if pullRequest == nil {
		return fail(404)
	}
	var request struct {
		Labels []string `json:"labels"`
	}
	decode(body, &request)
	for _, label := range request.Labels {
		if !carries(pullRequest.Labels, label) {
			pullRequest.Labels = append(pullRequest.Labels, label)
		}
	}
	return ok(pullRequest.Labels)
}

func (f *Fake) removeLabel(match []string, _ url.Values, _ []byte) answer {
	pullRequest := f.PullRequests[atoi(match[1])]
	if pullRequest == nil || !carries(pullRequest.Labels, match[2]) {
		return failed(404, "Label does not exist")
	}
	pullRequest.Labels = slices.DeleteFunc(pullRequest.Labels, func(label string) bool {
		return strings.EqualFold(label, match[2])
	})
	return ok(pullRequest.Labels)
}

// newestFirst is the issue and pull request numbers in the order GitHub
// lists them by default (sort=created, direction=desc): numbers are given in
// the order they are created, so the highest first.
func (f *Fake) newestFirst() []int {
	numbers := slices.Sorted(maps.Keys(f.PullRequests))
	slices.Reverse(numbers)
	return numbers
}

// listIssues lists open issues and pull requests with every label asked for,
// newest first.
func (f *Fake) listIssues(_ []string, query url.Values, _ []byte) answer {
	var items []any
	for _, number := range f.newestFirst() {
		issue := f.PullRequests[number]
		if query.Get("state") == "open" && issue.State != "OPEN" {
			continue
		}
		if labels := query.Get("labels"); labels != "" && !carries(issue.Labels, labels) {
			continue
		}
		item := map[string]any{"number": issue.Number, "title": issue.Title, "body": issue.Body}
		if !issue.Issue {
			// How GitHub marks the pull requests in a list of issues.
			item["pull_request"] = map[string]string{
				"url": fmt.Sprintf("%s/repos/%s/pulls/%d", f.Server.URL, Repository, issue.Number),
			}
		}
		items = append(items, item)
	}
	return f.paginate("/repos/"+Repository+"/issues", query, items)
}

func (f *Fake) createIssue(_ []string, _ url.Values, body []byte) answer {
	var request struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
	}
	decode(body, &request)
	number := f.nextNumber()
	f.PullRequests[number] = &PullRequest{Number: number, State: "OPEN", Title: request.Title, Body: request.Body,
		Labels: request.Labels, Issue: true}
	return created(map[string]any{"number": number})
}

func (f *Fake) getIssue(match []string, _ url.Values, _ []byte) answer {
	issue := f.PullRequests[atoi(match[1])]
	if issue == nil {
		return fail(404)
	}
	return ok(map[string]any{"number": issue.Number, "body": issue.Body})
}

func (f *Fake) getPermission(match []string, _ url.Values, _ []byte) answer {
	permission, found := f.Permissions[match[1]]
	if !found {
		return fail(404)
	}
	// As GitHub answers: permission only knows admin, write, read and none.
	role := permission
	switch role {
	case "maintain":
		permission = "write"
	case "triage":
		permission = "read"
	}
	mayTriage := !slices.Contains([]string{"read", "none"}, role)
	if custom := f.CustomRoles[match[1]]; custom != "" {
		role = custom
	}
	return ok(map[string]any{
		"permission": permission, "role_name": role,
		"user": map[string]any{"login": match[1], "permissions": map[string]bool{"triage": mayTriage}},
	})
}

func (f *Fake) updateIssue(match []string, _ url.Values, body []byte) answer {
	issue := f.PullRequests[atoi(match[1])]
	if issue == nil {
		return fail(404)
	}
	var request struct {
		Body *string `json:"body"`
	}
	decode(body, &request)
	if request.Body != nil {
		issue.Body = *request.Body
	}
	return ok(map[string]any{"number": issue.Number})
}

// AddIssue registers an issue.
func (f *Fake) AddIssue(number int, title string, labels ...string) *PullRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	issue := &PullRequest{Number: number, State: "OPEN", Title: title, Labels: labels, Issue: true}
	f.PullRequests[number] = issue
	return issue
}

// pullFiles lists the files a pull request changes since it left its base.
func (f *Fake) pullFiles(match []string, query url.Values, _ []byte) answer {
	pullRequest := f.PullRequests[atoi(match[1])]
	if pullRequest == nil {
		return fail(404)
	}
	changed, err := f.changedFiles(pullRequest)
	if err != nil {
		return failed(500, err.Error())
	}
	var items []any
	for _, name := range changed {
		items = append(items, map[string]string{"filename": name})
	}
	return f.paginate("/repos/"+Repository+"/pulls/"+match[1]+"/files", query, items)
}

// changedFiles are the paths a pull request changes against its base branch,
// noted as served.
func (f *Fake) changedFiles(pullRequest *PullRequest) ([]string, error) {
	changed, err := f.git("diff", "--name-only", "refs/heads/"+pullRequest.Base+"..."+pullRequest.Head)
	if err != nil {
		return nil, err
	}
	files := strings.Fields(changed)
	f.FilesServed[pullRequest.Number] = files
	return files, nil
}

func (f *Fake) listComments(match []string, query url.Values, _ []byte) answer {
	var items []any
	for _, comment := range f.Comments {
		if comment.PullRequest == atoi(match[1]) {
			items = append(items, comment)
		}
	}
	return f.paginate("/repos/"+Repository+"/issues/"+match[1]+"/comments", query, items)
}

func (f *Fake) createComment(match []string, _ url.Values, body []byte) answer {
	comment := &Comment{ID: f.id(), PullRequest: atoi(match[1])}
	decode(body, comment)
	f.Comments = append(f.Comments, comment)
	return created(comment)
}

func (f *Fake) editComment(match []string, _ url.Values, body []byte) answer {
	for _, comment := range f.Comments {
		if comment.ID == int64(atoi(match[1])) {
			decode(body, comment)
			return ok(comment)
		}
	}
	return fail(404)
}

func (f *Fake) deleteComment(match []string, _ url.Values, _ []byte) answer {
	if !f.deleteCommentLocked(int64(atoi(match[1]))) {
		return fail(404)
	}
	return answer{status: 204}
}

// DeleteComment deletes a comment, as a person tidying a thread does.
func (f *Fake) DeleteComment(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.deleteCommentLocked(id) {
		f.t.Fatalf("no comment %d to delete", id)
	}
}

// deleteCommentLocked deletes a comment, reporting whether there was one.
// The caller holds f.mu.
func (f *Fake) deleteCommentLocked(id int64) bool {
	before := len(f.Comments)
	f.Comments = slices.DeleteFunc(f.Comments, func(comment *Comment) bool { return comment.ID == id })
	return len(f.Comments) < before
}

func (f *Fake) react(match []string, _ url.Values, body []byte) answer {
	var request struct {
		Content string `json:"content"`
	}
	decode(body, &request)
	f.Reactions = append(f.Reactions, match[1]+":"+request.Content)
	return created(request)
}

// pulls ------------------------------------------------------------------------

func (f *Fake) pullJSON(pullRequest *PullRequest) map[string]any {
	return map[string]any{
		"number": pullRequest.Number, "state": strings.ToLower(pullRequest.State), "title": pullRequest.Title, "body": pullRequest.Body,
		"html_url": fmt.Sprintf("https://github.com/%s/pull/%d", Repository, pullRequest.Number),
		"head":     map[string]any{"ref": pullRequest.HeadRef, "sha": pullRequest.Head},
		"base":     map[string]any{"ref": pullRequest.Base},
	}
}

// headLabel is the "owner:branch" GitHub's head filter matches: the owner
// is the head repository's, so a fork's branch is not this repository's
// branch of the same name.
func (pullRequest *PullRequest) headLabel() string {
	owner, _, _ := strings.Cut(pullRequest.HeadRepo, "/")
	return owner + ":" + pullRequest.HeadRef
}

// listPulls lists pull requests, newest first. Issues share the map and
// the numbers, and are never listed.
func (f *Fake) listPulls(_ []string, query url.Values, _ []byte) answer {
	var items []any
	for _, number := range f.newestFirst() {
		pullRequest := f.PullRequests[number]
		if pullRequest.Issue {
			continue
		}
		if query.Get("state") == "open" && pullRequest.State != "OPEN" {
			continue
		}
		if head := query.Get("head"); head != "" && head != pullRequest.headLabel() {
			continue
		}
		if base := query.Get("base"); base != "" && base != pullRequest.Base {
			continue
		}
		items = append(items, f.pullJSON(pullRequest))
	}
	return f.paginate("/repos/"+Repository+"/pulls", query, items)
}

func (f *Fake) createPull(_ []string, _ url.Values, body []byte) answer {
	var request struct {
		Title string `json:"title"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Body  string `json:"body"`
	}
	decode(body, &request)
	head := f.Ref(request.Head)
	if head == "" {
		return failed(422, "head does not exist")
	}
	for _, pullRequest := range f.PullRequests {
		if pullRequest.State == "OPEN" && pullRequest.HeadRef == request.Head {
			return failed(422, "A pull request already exists")
		}
	}
	number := f.nextNumber()
	pullRequest := &PullRequest{Number: number, State: "OPEN", Base: request.Base, HeadRef: request.Head, HeadRepo: Repository,
		Head: head, Title: request.Title, Body: request.Body, Author: "merge-queue-bot", Batch: true}
	f.PullRequests[number] = pullRequest
	return created(f.pullJSON(pullRequest))
}

func (f *Fake) updatePull(match []string, _ url.Values, body []byte) answer {
	pullRequest := f.PullRequests[atoi(match[1])]
	if pullRequest == nil {
		return fail(404)
	}
	var request struct {
		State string `json:"state"`
		Base  string `json:"base"`
	}
	decode(body, &request)
	if request.State == "closed" && pullRequest.State == "OPEN" {
		pullRequest.State = "CLOSED"
	}
	if request.Base != "" {
		pullRequest.Base = request.Base
		// GitHub marks a pull request merged once its base holds its head,
		// retargeted onto one or not.
		f.markMerged(f.Ref("main"))
	}
	return ok(f.pullJSON(pullRequest))
}

// actions ----------------------------------------------------------------------

func (f *Fake) dispatch(match []string, _ url.Values, body []byte) answer {
	var request struct {
		Ref string `json:"ref"`
	}
	decode(body, &request)
	f.Dispatches = append(f.Dispatches, match[1]+"@"+request.Ref)
	return answer{status: 204}
}

func (f *Fake) workflowRuns(match []string, _ url.Values, _ []byte) answer {
	jobs, found := f.WorkflowJobs[match[1]]
	if !found {
		return ok(map[string]any{"workflow_runs": []any{}})
	}
	return ok(map[string]any{"workflow_runs": []any{map[string]any{"id": 9000 + jobs}}})
}

func (f *Fake) jobs(match []string, query url.Values, _ []byte) answer {
	count := atoi(match[1]) - 9000
	var items []any
	for i := range count {
		items = append(items, map[string]any{"id": i, "conclusion": "success"})
	}
	// A skipped job takes no runner slot.
	items = append(items, map[string]any{"id": count, "conclusion": "skipped"})
	a := f.paginate("/repos/"+Repository+"/actions/runs/"+match[1]+"/jobs", query, items)
	a.body = map[string]any{"jobs": a.body}
	return a
}

// workflowRunsOn lists the workflow runs of the check runs on a commit
// (?head_sha=), each a pull_request run of ci.yml, in progress until all of
// its check runs completed.
func (f *Fake) workflowRunsOn(_ []string, query url.Values, _ []byte) answer {
	var order []int64
	for _, checkRun := range f.Checks[query.Get("head_sha")] {
		if !slices.Contains(order, checkRun.WorkflowRun) {
			order = append(order, checkRun.WorkflowRun)
		}
	}
	items := []any{}
	for _, id := range order {
		items = append(items, map[string]any{
			"id": id, "path": ".github/workflows/ci.yml", "event": "pull_request", "status": f.workflowRunStatus(id),
			"pull_requests": []any{},
		})
	}
	return ok(map[string]any{"workflow_runs": items})
}

// getWorkflowRun answers a workflow run that has check runs.
func (f *Fake) getWorkflowRun(match []string, _ url.Values, _ []byte) answer {
	id := int64(atoi(match[1]))
	status := f.workflowRunStatus(id)
	if status == "" {
		return fail(404)
	}
	return ok(map[string]any{"id": id, "status": status})
}

// workflowRunStatus is "queued" for a workflow run whose rerun GitHub
// accepted and has not shown, "in_progress" for one with a check run that
// has not completed, "completed" for any other with check runs, and "" for
// none.
func (f *Fake) workflowRunStatus(id int64) string {
	if slices.Contains(f.unshownReruns, id) {
		return "queued"
	}
	status := ""
	for _, runs := range f.Checks {
		for _, checkRun := range runs {
			switch {
			case checkRun.WorkflowRun != id:
			case checkRun.Status != "completed":
				return "in_progress"
			default:
				status = "completed"
			}
		}
	}
	return status
}

// cancelWorkflowRun cancels every check run of a workflow run still going;
// GitHub refuses a run that already finished with 409.
func (f *Fake) cancelWorkflowRun(match []string, _ url.Values, _ []byte) answer {
	id := int64(atoi(match[1]))
	cancelled := false
	for _, runs := range f.Checks {
		for _, checkRun := range runs {
			if checkRun.WorkflowRun == id && checkRun.Status != "completed" {
				checkRun.Status, checkRun.Conclusion, checkRun.CompletedAt = "completed", "cancelled", f.tick()
				cancelled = true
			}
		}
	}
	if !cancelled {
		return failed(409, "Cannot cancel a workflow run that is completed.")
	}
	f.Cancelled = append(f.Cancelled, id)
	return answer{status: 202, body: map[string]any{}}
}

// rerunFailedJobs starts a new attempt, pending, of each failed or cancelled
// check in the workflow run. GitHub refuses a workflow run that has not
// completed, or has nothing to rerun.
func (f *Fake) rerunFailedJobs(match []string, _ url.Values, _ []byte) answer {
	id := int64(atoi(match[1]))
	if f.workflowRunStatus(id) != "completed" || !f.rerun(id, false) {
		f.RefusedReruns = append(f.RefusedReruns, id)
		return failed(403, "This workflow run cannot be rerun")
	}
	f.Reruns = append(f.Reruns, id)
	if f.LateReruns {
		f.unshownReruns = append(f.unshownReruns, id)
	} else {
		f.rerun(id, true)
	}
	return created(map[string]any{})
}

// ShowReruns adds the new attempts of the reruns accepted under LateReruns.
func (f *Fake) ShowReruns() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range f.unshownReruns {
		f.rerun(id, true)
	}
	f.unshownReruns = nil
}

// rerun reports whether the workflow run has a failed or cancelled check to
// rerun and, with start, adds a new attempt of each.
func (f *Fake) rerun(id int64, start bool) bool {
	rerun := false
	for sha, runs := range f.Checks {
		latest := map[string]*CheckRun{}
		for _, checkRun := range runs {
			if checkRun.WorkflowRun == id {
				latest[checkRun.Name] = checkRun
			}
		}
		for _, checkRun := range latest {
			if checkRun.Conclusion != "failure" && checkRun.Conclusion != "cancelled" {
				continue
			}
			rerun = true
			if !start {
				continue
			}
			attempt := &CheckRun{ID: f.id(), Name: checkRun.Name, Status: "queued", WorkflowRun: id,
				StartedAt: f.tick()}
			attempt.DetailsURL = fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", Repository, id, attempt.ID)
			attempt.App.ID = ActionsApp
			f.Checks[sha] = append(f.Checks[sha], attempt)
		}
	}
	return rerun
}

// Complete finishes the newest pending run of a check on sha.
func (f *Fake) Complete(sha, name, conclusion string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	runs := f.Checks[sha]
	for _, run := range slices.Backward(runs) {
		if run.Name == name {
			if run.Status == "completed" {
				return false
			}
			run.Status, run.Conclusion, run.CompletedAt = "completed", conclusion, f.tick()
			return true
		}
	}
	return false
}
