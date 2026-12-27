package setupcheck_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/setupcheck"
)

func example(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root(), "examples", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var pinned = regexp.MustCompile(`kensac/merge-queue@(\S+) # (\S+)`)

// init writes the examples with a repository's names in them. For the
// repository the examples describe, that is the examples themselves, byte
// for byte: nothing init writes is a second copy that could drift.
func TestTheSetupOfTheExamplesRepositoryIsTheExamples(t *testing.T) {
	t.Parallel()
	if got, want := setupcheck.Configuration("main", []string{"ci.yml"}), example(t, "merge-queue.toml"); got != want {
		t.Errorf("the configuration for main and ci.yml is not examples/merge-queue.toml:\n%s", got)
	}
	want := example(t, "merge-queue.yml")
	pin := pinned.FindStringSubmatch(want)
	if pin == nil {
		t.Fatal("examples/merge-queue.yml pins no release")
	}
	c := config.Default()
	got, err := setupcheck.Workflow(&c, []string{"CI"}, false, setupcheck.Pin{Ref: pin[1], Version: pin[2]})
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("the workflow for the defaults and CI is not examples/merge-queue.yml:\n%s", got)
	}
}

// A repository with its own base, labels, prefix and several check
// workflows gets a setup the queue's own check passes.
func TestASetupWithOtherNamesLoadsAndPassesTheCheck(t *testing.T) {
	t.Parallel()
	text := setupcheck.Configuration("trunk", []string{"build.yml", "lint.yml"})
	text = strings.Replace(text, `label = "ready-to-merge"`, `label = "queue me"`, 1)
	text = strings.Replace(text, `hotfix_label = "ready-to-merge:hotfix"`, `hotfix_label = "urgent"`, 1)
	text = strings.Replace(text, `batch_branch_prefix = "merge-queue/batch-"`, `batch_branch_prefix = "mq/b-"`, 1)
	text = strings.Replace(text, "# [dashboard]", "[dashboard]\nissue = true\nlabel = \"queue:board\"", 1)
	c, err := config.ParseTOML(text)
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if c.Base != "trunk" || !slices.Equal(c.CheckWorkflows, []string{"build.yml", "lint.yml"}) {
		t.Fatalf("base = %q, workflows = %q", c.Base, c.CheckWorkflows)
	}
	pin := setupcheck.Pin{Ref: "0123abc", Version: "v9.9.9"}
	workflow, err := setupcheck.Workflow(&c, []string{"Build", "it's on"}, true, pin)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"workflows: [Build, 'it''s on']",
		`contains(fromJSON('["Build","it''s on"]'), github.event.workflow_run.name)`,
		"- cron: '0 * * * *'",
		"startsWith(github.event.workflow_run.head_branch, 'mq/b-')",
		"startsWith(github.event.label.name, 'queue me')",
		"contains(github.event.pull_request.labels.*.name, 'urgent')",
		"contains(github.event.issue.labels.*.name, 'queue:board')",
		"uses: kensac/merge-queue@0123abc # v9.9.9",
	} {
		if !strings.Contains(workflow, want) {
			t.Errorf("the workflow does not say %q", want)
		}
	}
	for _, gone := range []string{"'ready-to-merge", "[CI]", "'CI'", "*/5", "<commit>", "'merge-queue:dashboard'"} {
		if strings.Contains(workflow, gone) {
			t.Errorf("the workflow still says %q", gone)
		}
	}
	dir := repository(t, map[string]string{
		"merge-queue.yml": workflow, "build.yml": "on: pull_request\n", "lint.yml": "on: pull_request\n",
	})
	problems := setupcheck.Problems(dir, &c, filepath.Join(dir, ".github", "workflows", "merge-queue.yml"))
	if len(problems) > 0 {
		t.Errorf("the check finds %q", problems)
	}
}

func TestAWorkflowNeedsACheckWorkflowToTriggerOn(t *testing.T) {
	t.Parallel()
	c := config.Default()
	if _, err := setupcheck.Workflow(&c, nil, false, setupcheck.Pin{}); err == nil {
		t.Fatal("a workflow triggered by no check workflow was written")
	}
}

// A name YAML would read as something other than that string is quoted in
// the trigger's list.
func TestAWorkflowNameIsQuotedWhereYAMLWouldMisreadIt(t *testing.T) {
	t.Parallel()
	c := config.Default()
	for name, want := range map[string]string{
		"CI": "[CI]", "on": "['on']", "Build and test": "['Build and test']",
		".github/workflows/ci.yml": "['.github/workflows/ci.yml']", "No": "['No']",
	} {
		workflow, err := setupcheck.Workflow(&c, []string{name}, false, setupcheck.Pin{Ref: "abc", Version: "v1.0.0"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(workflow, "workflows: "+want+"\n") {
			t.Errorf("%q is not written as %s", name, want)
		}
	}
}

func TestTheNameOfAWorkflowIsItsNameKeyOrItsPath(t *testing.T) {
	t.Parallel()
	dir := repository(t, map[string]string{
		"plain.yml":   "# CI\nname: Build and test # every push\non: push\n",
		"single.yml":  "name: 'it''s CI'\njobs:\n  a:\n    name: not this\n",
		"double.yml":  "name: \"CI: \\\"all\\\"\"\n",
		"none.yml":    "on: push\njobs:\n  a:\n    name: not this\n",
		"comment.yml": "name: # nothing\non: push\n",
		"both.yml":    "name: 'CI' # quoted\n",
		"crlf.yml":    "name: CI\r\non: push\r\n",
	})
	for file, want := range map[string]string{
		"plain.yml": "Build and test", "single.yml": "it's CI", "double.yml": `CI: "all"`,
		"none.yml": ".github/workflows/none.yml", "comment.yml": ".github/workflows/comment.yml", "both.yml": "CI",
		"crlf.yml": "CI",
	} {
		if got, err := setupcheck.WorkflowName(dir, file); err != nil || got != want {
			t.Errorf("%s: name = %q, %v; want %q", file, got, err, want)
		}
	}
	if _, err := setupcheck.WorkflowName(dir, "missing.yml"); err == nil {
		t.Error("a missing workflow has a name")
	}
}

func TestTheWorkflowsOfACheckoutAreToldApart(t *testing.T) {
	t.Parallel()
	dir := repository(t, map[string]string{
		"ci.yml":           "on:\n  pull_request:\n  push:\n",
		"lint.yaml":        "on: [push, pull_request]\n",
		"deploy.yml":       "on:\n  push:\n",
		"target.yml":       "on:\n  pull_request_target:\n",
		"merge-queue.yml":  caller(t),
		"dashboard.yml":    "on:\n  issues:\njobs:\n  a:\n    steps:\n      - uses: kensac/merge-queue@abc\n        with:\n          mode: command\n",
		"notes.txt":        "on: pull_request\n",
		"queue-and-ci.yml": "on:\n  pull_request:\njobs:\n  a:\n    steps:\n      - uses: kensac/merge-queue@abc\n",
	})
	checks, err := setupcheck.PullRequestWorkflows(dir)
	if err != nil || !slices.Equal(checks, []string{"ci.yml", "lint.yaml"}) {
		t.Errorf("pull request workflows = %q, %v", checks, err)
	}
	queues, err := setupcheck.ReconcileWorkflows(dir)
	if err != nil || !slices.Equal(queues, []string{"merge-queue.yml", "queue-and-ci.yml"}) {
		t.Errorf("reconcile workflows = %q, %v", queues, err)
	}
	if found, err := setupcheck.PullRequestWorkflows(t.TempDir()); err != nil || found != nil {
		t.Errorf("a checkout without workflows has %q, %v", found, err)
	}
}

// An event is a trigger only where `on:` names it.
func TestTriggersAreReadFromTheOnBlockOnly(t *testing.T) {
	t.Parallel()
	example := []string{"pull_request_target", "issue_comment", "issues", "workflow_run", "schedule", "workflow_dispatch"}
	if got := setupcheck.Triggers(caller(t)); !slices.Equal(got, example) {
		t.Errorf("the example triggers on %q, want %q", got, example)
	}
	for text, want := range map[string][]string{
		"on: push # only\n":                       {"push"},
		"'on': [push, pull_request]\r\njobs:\r\n": {"push", "pull_request"},
		"on:\n  - push\n  - 'schedule'\n":         {"push", "schedule"},
		"name: x\n":                               nil,
		"on:\n  push:\n    branches: [main]\n  # issues:\n\n  schedule: # nightly\n    - cron: x\npermissions:\n  issues: write\n": {"push", "schedule"},
	} {
		if got := setupcheck.Triggers(text); !slices.Equal(got, want) {
			t.Errorf("%q triggers on %q, want %q", text, got, want)
		}
	}
}

// A configuration that leaves a key or a table out still gets it.
func TestAKeyIsSetWhereverTheConfigurationHasRoomForIt(t *testing.T) {
	t.Parallel()
	text := setupcheck.Configuration("trunk", []string{"ci.yml"})
	withoutBase := strings.Replace(text, "base = \"trunk\"\n", "", 1)
	if withoutBase == text {
		t.Fatal("the configuration has no base line to remove")
	}
	// A name is written as a TOML string, whatever is in it.
	if c, err := config.ParseTOML(setupcheck.Configuration(`a"b\c`, []string{"ci.yml"})); err != nil || c.Base != `a"b\c` {
		t.Errorf("base = %q, %v", c.Base, err)
	}
	beforeChecks, _, found := strings.Cut(text, "[checks]")
	if !found {
		t.Fatal("the configuration has no [checks] table to remove")
	}
	for name, start := range map[string]string{
		"no base key":     withoutBase,
		"no checks table": beforeChecks,
		"nothing":         "",
	} {
		c, err := config.ParseTOML(setupcheck.ConfigurationFrom(start, "develop", []string{"a.yml"}))
		if err != nil || c.Base != "develop" || !slices.Equal(c.CheckWorkflows, []string{"a.yml"}) {
			t.Errorf("%s: base = %q, workflows = %q, %v", name, c.Base, c.CheckWorkflows, err)
		}
	}
}

// What a workflow_run trigger names is read back as init writes it.
func TestTheWorkflowsATriggerNamesAreReadBack(t *testing.T) {
	t.Parallel()
	c := config.Default()
	names := []string{"CI", "it's on, twice", `say "hi"`, ".github/workflows/lint.yml"}
	workflow, err := setupcheck.Workflow(&c, names, false, setupcheck.Pin{Ref: "abc", Version: "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if got, listed := setupcheck.CompletionsOf(workflow); !listed || !slices.Equal(got, names) {
		t.Errorf("read %q, %v; want %q", got, listed, names)
	}
	if got, listed := setupcheck.CompletionsOf("on:\n  workflow_run:\n    workflows: [\"A\", B] # two\n"); !listed || !slices.Equal(got, []string{"A", "B"}) {
		t.Errorf("read %q, %v", got, listed)
	}
	// A block sequence is not read, and nothing is said of it.
	if got, listed := setupcheck.CompletionsOf("on:\n  workflow_run:\n    workflows:\n      - CI\n"); listed {
		t.Errorf("read %q from a block sequence", got)
	}
}
