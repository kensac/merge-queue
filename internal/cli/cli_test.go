package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/cli"
)

// These tests run one at a time: Main sets the process's default logger to
// write to the stderr it is given, as a command's entry point should, so two
// at once would log into each other's output.

func root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func run(t *testing.T, dir string, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), args, cli.Env{
		Getenv:  func(name string) string { return env[name] },
		Stdout:  &stdout,
		Stderr:  &stderr,
		Version: "v9.9.9",
		Dir:     dir,
	})
	return code, stdout.String(), stderr.String()
}

func TestVersionPrintsTheBuiltVersion(t *testing.T) {
	if code, out, _ := run(t, t.TempDir(), nil, "version"); code != 0 || out != "v9.9.9\n" {
		t.Fatalf("code = %d, out = %q", code, out)
	}
}

func TestUsageErrorsExitTwoAndSayWhy(t *testing.T) {
	cases := map[string][]string{
		"an action is required":       nil,
		`unknown action "nope"`:       {"nope"},
		"only makes sense with --dry": {"run", "--assume-labelled", "1"},
		"unexpected arguments":        {"run", "extra"},
		"must not be negative":        {"event", "--watch-minutes", "-1"},
		// A watch that is not a number, or too long for a duration to hold,
		// would have a deadline already past.
		"NaN is not a time":   {"event", "--watch-minutes", "NaN"},
		"+Inf is not a time":  {"event", "--watch-minutes", "Inf"},
		"1e+12 is not a time": {"event", "--watch-minutes", "1e12"},
		// A malformed list is a usage error, said before anything is read.
		`--assume-labelled: "x" is not a pull request number`: {"run", "--dry-run", "--assume-labelled", "1, x"},
		`--assume-labelled: "0" is not a pull request number`: {"run", "--dry-run", "--assume-labelled", "0"},
	}
	for says, args := range cases {
		code, _, stderr := run(t, t.TempDir(), nil, args...)
		if code != 2 || !strings.Contains(stderr, says) {
			t.Errorf("%v: code = %d, stderr = %q", args, code, stderr)
		}
	}
}

func writeRepository(t *testing.T, workflows map[string]string, toml string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".github"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range workflows {
		path := filepath.Join(dir, ".github", "workflows", name)
		_ = os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".github", "merge-queue.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCheckSetupPassesTheExampleAndNamesEachProblem(t *testing.T) {
	example, err := os.ReadFile(filepath.Join(root(), "examples", "merge-queue.yml"))
	if err != nil {
		t.Fatal(err)
	}
	toml, err := os.ReadFile(filepath.Join(root(), "examples", "merge-queue.toml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := writeRepository(t, map[string]string{"merge-queue.yml": string(example), "ci.yml": "on: pull_request\n"},
		string(toml))
	env := map[string]string{"GITHUB_WORKFLOW_REF": "o/r/.github/workflows/merge-queue.yml@refs/heads/main"}
	if code, out, _ := run(t, dir, env, "check-setup"); code != 0 || out != "" {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	if err := os.Remove(filepath.Join(dir, ".github", "workflows", "ci.yml")); err != nil {
		t.Fatal(err)
	}
	code, out, _ := run(t, dir, env, "check-setup")
	if code != 1 || out != "Error: .github/workflows/ci.yml is named in the configuration and does not exist\n" {
		t.Fatalf("code = %d, out = %q", code, out)
	}
}

func TestCheckSetupReportsABadConfiguration(t *testing.T) {
	dir := writeRepository(t, nil, "[queue]\ntypo = 1\n")
	code, out, _ := run(t, dir, nil, "check-setup")
	if code != 1 || !strings.Contains(out, `unknown keys in [queue]: "typo"`) {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	code, out, _ = run(t, dir, nil, "check-setup", "--config", "missing.toml")
	if code != 1 || !strings.Contains(out, "missing.toml") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
}

func TestCommandModeRefusesAnyOtherEvent(t *testing.T) {
	dir := writeRepository(t, nil, "[checks]\nworkflows = [\"ci.yml\"]\n")
	env := map[string]string{"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "t", "GITHUB_EVENT_NAME": "push"}
	if code, _, stderr := run(t, dir, env, "command"); code != 1 || !strings.Contains(stderr, "issue_comment") {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
}

func TestCommandModeReadsAnIssuesEvent(t *testing.T) {
	dir := writeRepository(t, nil, "[checks]\nworkflows = [\"ci.yml\"]\n[dashboard]\nissue = true\n")
	event := filepath.Join(dir, "event.json")
	env := map[string]string{"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "t", "GITHUB_EVENT_NAME": "issues",
		"GITHUB_EVENT_PATH": event}
	// An edit of another issue needs nothing from GitHub.
	other := `{"action":"edited","issue":{"number":5,"body":"- [x] <!-- mq:action=reconcile -->","labels":[]},"sender":{"login":"a"}}`
	if err := os.WriteFile(event, []byte(other), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(t, dir, env, "command", "--reconcile-workflow", "merge-queue.yml"); code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
	if err := os.WriteFile(event, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(t, dir, env, "command"); code != 1 || !strings.Contains(stderr, "reading the event") {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
}

// GitHub Enterprise Server has GraphQL outside its REST root, and Actions
// says where in GITHUB_GRAPHQL_URL. This server knows only what the read of
// the pull requests needs, so the reconcile fails after it: the snapshot's
// first failed read stops the others, so the rest fail only once that one has
// been asked for.
func TestGraphQLIsAskedWhereActionsSaysItIs(t *testing.T) {
	dir := writeRepository(t, nil, "[checks]\nworkflows = [\"ci.yml\"]\n")
	var mu sync.Mutex
	var posted []string
	asked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			mu.Lock()
			posted = append(posted, r.URL.Path)
			if len(posted) == 1 {
				close(asked)
			}
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"data": {}}`)
		case r.URL.Path == "/api/v3/repos/o/r/branches/main":
			_, _ = fmt.Fprint(w, `{"protection": {"required_status_checks": {"contexts": ["check"]}}}`)
		case strings.Contains(r.URL.Path, "/contents/"), strings.Contains(r.URL.Path, "/protection/"), strings.Contains(r.URL.Path, "/rules/"):
			// The state and the required checks, read before the pull requests.
			w.WriteHeader(http.StatusNotFound)
		default:
			select {
			case <-asked:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	env := map[string]string{"GITHUB_REPOSITORY": "o/r", "GITHUB_TOKEN": "t",
		"GITHUB_API_URL": server.URL + "/api/v3", "GITHUB_GRAPHQL_URL": server.URL + "/api/graphql"}
	code, _, stderr := run(t, dir, env, "run", "--dry-run")
	if code != 1 || !slices.Equal(posted, []string{"/api/graphql"}) {
		t.Fatalf("code = %d, posted to %v, stderr = %q", code, posted, stderr)
	}
}
