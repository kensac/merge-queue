package setupcheck_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/setupcheck"
)

func root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func caller(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root(), "examples", "merge-queue.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func repository(t *testing.T, workflows map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range workflows {
		path := filepath.Join(dir, ".github", "workflows", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func parse(t *testing.T, text string) *config.Config {
	t.Helper()
	c, err := config.ParseTOML(text)
	if err != nil {
		t.Fatal(err)
	}
	return &c
}

func TestTheExampleConfigurationAndWorkflowAreAWorkingSetup(t *testing.T) {
	t.Parallel()
	c, err := config.Load(filepath.Join(root(), "examples", "merge-queue.toml"))
	if err != nil {
		t.Fatal(err)
	}
	workflows := map[string]string{"merge-queue.yml": caller(t)}
	for _, name := range c.CheckWorkflows {
		workflows[name] = "on: pull_request\n"
	}
	dir := repository(t, workflows)
	if found := setupcheck.Problems(dir, &c, filepath.Join(dir, ".github/workflows/merge-queue.yml")); len(found) != 0 {
		t.Fatalf("problems = %v", found)
	}
}

func TestAConfiguredWorkflowThatDoesNotExistIsAProblem(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\", \"scan.yml\"]\n")
	dir := repository(t, map[string]string{"ci.yml": "on: pull_request\n"})
	want := []string{".github/workflows/scan.yml is named in the configuration and does not exist"}
	if found := setupcheck.Problems(dir, c, ""); !slices.Equal(found, want) {
		t.Fatalf("problems = %v", found)
	}
}

func TestAWorkflowDispatchedAfterLandingMustBeDispatchable(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\"]\nafter_land_dispatch = [\"build.yml\", \"deploy.yml\"]\n")
	dir := repository(t, map[string]string{
		"ci.yml": "on: pull_request\n", "build.yml": "on:\n  push:\n", "deploy.yml": "on:\n  workflow_dispatch:\n",
	})
	want := []string{".github/workflows/build.yml is dispatched after landing and has no workflow_dispatch"}
	if found := setupcheck.Problems(dir, c, ""); !slices.Equal(found, want) {
		t.Fatalf("problems = %v", found)
	}
}

func TestTheCallingWorkflowMustFilterByTheConfiguredNames(t *testing.T) {
	t.Parallel()
	c := parse(t, "[queue]\nlabel = \"queue-me\"\n[checks]\nworkflows = [\"ci.yml\"]\n")
	dir := repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": caller(t)})
	want := []string{".github/workflows/merge-queue.yml does not filter events by 'queue-me'"}
	if found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml")); !slices.Equal(found, want) {
		t.Fatalf("problems = %v", found)
	}
}

func TestEveryFormOfADispatchTriggerIsRecognised(t *testing.T) {
	t.Parallel()
	cases := map[string]bool{
		"on:\n  workflow_dispatch:\n":                 true,
		"on:\n  workflow_dispatch:\n    inputs: {}\n": true,
		"on: [push, workflow_dispatch]\n":             true,
		"on: workflow_dispatch\n":                     true,
		"'on':\n  - push\n  - workflow_dispatch\n":    true,
		"on:\n  push:\n":                              false,
		"on: [push]\n# workflow_dispatch: later\n":    false,
	}
	for text, want := range cases {
		if got := setupcheck.Dispatchable(text); got != want {
			t.Errorf("Dispatchable(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestTheCallingWorkflowMustBeDispatchableToHandOver(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\"]\n")
	text := strings.Replace(caller(t), "  workflow_dispatch:\n", "", 1)
	dir := repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": text})
	want := []string{".github/workflows/merge-queue.yml has no workflow_dispatch to hand over to"}
	if found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml")); !slices.Equal(found, want) {
		t.Fatalf("problems = %v", found)
	}
}

func TestACallerThatReceivesCommentsWithoutCommandModeIsAProblem(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\"]\n")
	text := strings.ReplaceAll(caller(t), "mode: command", "mode: reconcile")
	dir := repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": text})
	found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml"))
	if len(found) != 1 || !strings.Contains(found[0], "`mode: command`") {
		t.Fatalf("problems = %v", found)
	}
}

func TestTheCallingWorkflowIsReadFromTheWorkflowRef(t *testing.T) {
	t.Parallel()
	got := setupcheck.CallingWorkflowFrom("/r", "owner/repo/.github/workflows/queue.yml@refs/heads/main")
	if got != filepath.Join("/r", ".github/workflows/queue.yml") {
		t.Fatalf("calling workflow = %q", got)
	}
	if got := setupcheck.CallingWorkflowFrom("/r", ""); got != "" {
		t.Fatalf("calling workflow off Actions = %q", got)
	}
}
