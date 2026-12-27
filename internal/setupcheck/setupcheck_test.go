package setupcheck_test

import (
	"os"
	"path/filepath"
	"regexp"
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
	want := []string{".github/workflows/scan.yml, named in [checks] workflows, does not exist"}
	if found := setupcheck.Problems(dir, c, ""); !slices.Equal(found, want) {
		t.Fatalf("problems = %v", found)
	}
}

// One file named by two keys is one problem, and a directory is no workflow.
func TestAMissingWorkflowIsReportedOnce(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\", \"nested\"]\nafter_land_dispatch = [\"ci.yml\"]\n")
	dir := repository(t, map[string]string{"nested/other.yml": "on: push\n"})
	want := []string{
		".github/workflows/ci.yml, named in [checks] workflows, does not exist",
		".github/workflows/nested, named in [checks] workflows, does not exist",
	}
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
	want := []string{".github/workflows/build.yml ([checks] after_land_dispatch) is dispatched after a landing and has no " +
		"workflow_dispatch trigger: add `workflow_dispatch:` under its `on:`"}
	if found := setupcheck.Problems(dir, c, ""); !slices.Equal(found, want) {
		t.Fatalf("problems = %v", found)
	}
}

func TestASecondStageWorkflowMustExistAndBeDispatchable(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\"]\n"+
		"second_stage_workflows = [\"e2e.yml\", \"load.yml\", \"smoke.yml\"]\nsecond_stage_checks = [\"e2e\"]\n")
	dir := repository(t, map[string]string{
		"ci.yml": "on: pull_request\n", "e2e.yaml": "on:\n  workflow_dispatch:\n",
		"load.yml": "on:\n  push:\n", "smoke.yml": "on:\n  workflow_dispatch:\n",
	})
	want := []string{
		".github/workflows/e2e.yml, named in [checks] second_stage_workflows, does not exist",
		".github/workflows/load.yml ([checks] second_stage_workflows) is dispatched on batch branches for the second " +
			"stage and has no workflow_dispatch trigger: add `workflow_dispatch:` under its `on:`",
	}
	if found := setupcheck.Problems(dir, c, ""); !slices.Equal(found, want) {
		t.Fatalf("problems = %v", found)
	}
}

func TestTheCallingWorkflowMustFilterByTheConfiguredNames(t *testing.T) {
	t.Parallel()
	c := parse(t, "[queue]\nlabel = \"queue-me\"\n[checks]\nworkflows = [\"ci.yml\"]\n")
	dir := repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": caller(t)})
	want := []string{".github/workflows/merge-queue.yml does not filter events by 'queue-me' ([queue] label): its `if:` must name " +
		"it, quoted like that, or the events it filters by another name never start a reconcile"}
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
		// The forms YAML also allows.
		"on:\n  - push\n  - workflow_dispatch # by hand\n":               true,
		"on:\n- push\n- workflow_dispatch\njobs: {}\n":                   true,
		"on: workflow_dispatch # by hand\n":                              true,
		"on: {push: {}, workflow_dispatch: {}}\n":                        true,
		"on: [push,\n  workflow_dispatch]\n":                             true,
		"on:\n  [push, workflow_dispatch]\n":                             true,
		"on:\n  {\n    push: {},\n    workflow_dispatch: {}\n  }\n":      true,
		"on:\n  {push: {branches: [workflow_dispatch]}}\n":               false,
		"on:\n  \"workflow_dispatch\":\n":                                true,
		"on:\r\n  push:\r\n\r\n  workflow_dispatch:\r\njobs: {}\r\n":     true,
		"# the queue\non: # every event\n  workflow_dispatch:\n":         true,
		"on:\n  push:\n    # workflow_dispatch:\n":                       false,
		"on: {push: {branches: [workflow_dispatch]}}\n":                  false,
		"on:\n  push:\n    branches:\n      - workflow_dispatch\n":       false,
		"on:\n  workflow_call:\n    inputs:\n      workflow_dispatch:\n": false,
		// A key of that name outside on: is no trigger.
		"on:\n  push:\njobs:\n  a:\n    steps:\n      - with:\n          workflow_dispatch: true\n": false,
		"name: no triggers\n": false,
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
	want := []string{".github/workflows/merge-queue.yml has no workflow_dispatch trigger, which the watch hands over through " +
		"and a /queue command starts a reconcile with: add `workflow_dispatch:` under its `on:`"}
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

func TestTheDashboardNeedsAWorkflowThatActsOnItsEdits(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\"]\n[dashboard]\nissue = true\n")
	without := strings.Replace(caller(t), "  issues:\n    types: [edited]\n", "", 1)
	dir := repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": without})
	found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml"))
	if len(found) != 1 || !strings.Contains(found[0], "[dashboard] issue is on") {
		t.Fatalf("problems = %v", found)
	}
	off := parse(t, "[checks]\nworkflows = [\"ci.yml\"]\n")
	if found := setupcheck.Problems(dir, off, filepath.Join(dir, ".github/workflows/merge-queue.yml")); len(found) != 0 {
		t.Fatalf("without the dashboard, problems = %v", found)
	}
	// A workflow of its own does, as where an Actions policy limits the
	// queue's workflow's events.
	dir = repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": without,
		"dashboard.yml": "on:\n  issues:\n    types:\n      - edited\njobs:\n  boxes:\n    steps:\n      - uses: kensac/merge-queue@x\n        with:\n          mode: command\n"})
	if found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml")); len(found) != 0 {
		t.Fatalf("with a dashboard workflow, problems = %v", found)
	}
}

func TestTheDashboardsWorkflowMustNotFilterByAnotherLabel(t *testing.T) {
	t.Parallel()
	c := parse(t, "[checks]\nworkflows = [\"ci.yml\"]\n[dashboard]\nissue = true\nlabel = \"queue-dashboard\"\n")
	// The example filters by the default label, so with the label renamed
	// every ticked box is dropped.
	dir := repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": caller(t)})
	found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml"))
	if len(found) != 1 || !strings.Contains(found[0], "'queue-dashboard'") {
		t.Fatalf("problems = %v", found)
	}
	renamed := strings.ReplaceAll(caller(t), "'merge-queue:dashboard'", "'queue-dashboard'")
	dir = repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": renamed})
	if found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml")); len(found) != 0 {
		t.Fatalf("filtering by the label, problems = %v", found)
	}
	// Without a label filter, every edit reaches the queue, which drops the
	// ones on other issues itself.
	unfiltered := strings.Replace(caller(t),
		"contains(github.event.issue.labels.*.name, 'merge-queue:dashboard') &&", "", 1)
	if unfiltered == caller(t) {
		t.Fatal("the example no longer filters the dashboard's edits by its label")
	}
	dir = repository(t, map[string]string{"ci.yml": "", "merge-queue.yml": unfiltered})
	if found := setupcheck.Problems(dir, c, filepath.Join(dir, ".github/workflows/merge-queue.yml")); len(found) != 0 {
		t.Fatalf("not filtering by a label, problems = %v", found)
	}
}

func TestAnIssuesTriggerIsReadFromTheOnBlockOnly(t *testing.T) {
	t.Parallel()
	mode := "\njobs:\n  a:\n    steps:\n      - with:\n          mode: command\n"
	for text, acts := range map[string]bool{
		"on:\n  issues:\n    types: [edited]" + mode:                      true,
		"on:\n  issues:\n    types: [opened]" + mode:                      false,
		"on:\n  issues:" + mode:                                           true,
		"on:\n  issues: {}" + mode:                                        true,
		"on: [issues, issue_comment]" + mode:                              true,
		"on: issue_comment" + mode:                                        false,
		"on:\n  issue_comment:\npermissions:\n  issues: write" + mode:     false,
		"on:\n  issues:\n    types: [edited]\njobs:\n  a:\n    steps: []": false,
		// The forms YAML also allows.
		"on:\n  issues:\n    types: [opened,\n      edited]" + mode:                          true,
		"on:\n  issues:\n    types:\n    - opened\n    - edited" + mode:                      true,
		"on:\n  issues: {types: [opened, edited]}" + mode:                                    true,
		"on:\n  issues: {types: [opened]}" + mode:                                            false,
		"on:\r\n  issue_comment:\r\n\r\n  issues:\r\n    types: [edited]\r\n" + mode:         true,
		"on:\n  issues:\n    # all types, edited too\n    types: [opened]" + mode:            false,
		"on:\n  issues:\n    types: [opened] # not edited" + mode:                            false,
		"on:\n  issues:\n    types:\n      - opened\n  push:\n    branches: [edited]" + mode: false,
		// An input called issues is no trigger.
		"on:\n  workflow_dispatch:\n    inputs:\n      issues:\n        type: string" + mode: false,
	} {
		if got := setupcheck.ActsOnDashboardEdits(text); got != acts {
			t.Errorf("%q: acts = %v, want %v", text, got, acts)
		}
	}
}

// releasePin is a release the documented setup names: the comment on a
// pinned `uses:` line, or the version check-setup is run at.
var releasePin = regexp.MustCompile("kensac/merge-queue@\\S+ # (v[^\\s`]+)|cmd/merge-queue@(v[^\\s`]+)")

// A user copies the documented setup as it stands, so it must name the
// release the docs describe: an older one may lack, or reject, what they
// configure.
func TestTheDocumentedSetupPinsTheCurrentRelease(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(root(), "release", "VERSION"))
	if err != nil {
		t.Fatal(err)
	}
	release := strings.TrimSpace(string(data))
	if strings.Contains(release, "-") {
		t.Skipf("%s is a pre-release; the docs pin the last release", release)
	}
	pins := 0
	for _, name := range []string{"README.md", filepath.Join("examples", "merge-queue.yml")} {
		text, err := os.ReadFile(filepath.Join(root(), name))
		if err != nil {
			t.Fatal(err)
		}
		for _, match := range releasePin.FindAllStringSubmatch(string(text), -1) {
			pins++
			if pin := match[1] + match[2]; pin != release {
				t.Errorf("%s names %s in %q, not the current release %s (scripts/release-files.sh %s rewrites it)",
					name, pin, match[0], release, release)
			}
		}
	}
	if pins == 0 {
		t.Fatal("found no release pin in README.md or examples/merge-queue.yml")
	}
}

// The README's Actions policy is an allowlist, so an event of the example
// workflow it leaves out is blocked once a user applies it.
func TestTheREADMEPolicyAllowsEveryEventOfTheExampleWorkflow(t *testing.T) {
	t.Parallel()
	readme, err := os.ReadFile(filepath.Join(root(), "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	list := regexp.MustCompile(`"allowed_events":\s*\[([^\]]*)\]`).FindSubmatch(readme)
	if list == nil {
		t.Fatal("README.md has no allowed_events list")
	}
	allowed := regexp.MustCompile(`"([a-z_]+)"`).FindAllSubmatch(list[1], -1)
	events := map[string]bool{}
	for _, event := range allowed {
		events[string(event[1])] = true
	}
	triggers := exampleTriggers(t)
	if len(triggers) == 0 {
		t.Fatal("found no trigger under on: in examples/merge-queue.yml")
	}
	for _, event := range triggers {
		if !events[event] {
			t.Errorf("the example workflow triggers on %s, which the README's policy does not allow", event)
		}
	}
}

// exampleTriggers is the events the example workflow's on: names, in its
// inline value (on: push, on: [push, schedule]) or as the entries of its
// block at the block's own indent, keys or list items.
func exampleTriggers(t *testing.T) []string {
	t.Helper()
	onKey := regexp.MustCompile(`^["']?on["']?\s*:\s*(.*)$`)
	lines := strings.Split(strings.ReplaceAll(caller(t), "\r\n", "\n"), "\n")
	for i, line := range lines {
		match := onKey.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if inline := strings.TrimSpace(match[1]); inline != "" && !strings.HasPrefix(inline, "#") {
			return regexp.MustCompile(`[a-z_]+`).FindAllString(inline, -1)
		}
		var names []string
		indent := ""
		for _, entry := range lines[i+1:] {
			text := strings.TrimSpace(entry)
			if text == "" || strings.HasPrefix(text, "#") {
				continue
			}
			if !strings.HasPrefix(entry, " ") {
				break
			}
			if indent == "" {
				indent = entry[:len(entry)-len(strings.TrimLeft(entry, " "))]
			}
			if strings.HasPrefix(entry, indent) && !strings.HasPrefix(entry, indent+" ") {
				names = append(names, strings.TrimSuffix(strings.Fields(strings.TrimPrefix(text, "- "))[0], ":"))
			}
		}
		return names
	}
	t.Fatal("examples/merge-queue.yml has no on: key")
	return nil
}
