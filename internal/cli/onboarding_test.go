package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/cli"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

const (
	configFile   = ".github/merge-queue.toml"
	workflowFile = ".github/workflows/merge-queue.yml"
	// releaseCommit is the commit of the release the tests' binary is (v9.9.9).
	releaseCommit = "0123456789abcdef0123456789abcdef01234567"
)

// checkout is a clone of a repository on the fake GitHub, whose only
// workflow is ci.yml (named CI), and the environment of a person signed in.
func checkout(t *testing.T) (*fakegithub.Fake, *testutil.Remote, map[string]string) {
	t.Helper()
	remote := testutil.NewRemote(t)
	gh := fakegithub.New(t, remote.Bare)
	gh.Setup.Releases = map[string]string{"v9.9.9": releaseCommit}
	path := filepath.Join(remote.Clone, ".github", "workflows", "ci.yml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("name: CI\non:\n  pull_request:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return gh, remote, map[string]string{
		"GITHUB_REPOSITORY": fakegithub.Repository, "GITHUB_TOKEN": "t", "GITHUB_API_URL": gh.URL(),
	}
}

// runDev runs a build that is not a release's.
func runDev(dir string, env map[string]string, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), args, cli.Env{
		Getenv: func(name string) string { return env[name] },
		Stdout: &stdout, Stderr: &stderr, Version: "dev", Dir: dir,
	})
	return code, stdout.String(), stderr.String()
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestHelpPrintsTheActionsAndExamples(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		code, out, _ := run(t, t.TempDir(), nil, arg)
		if code != 0 || !strings.Contains(out, "init ") || !strings.Contains(out, "merge-queue doctor") ||
			!strings.Contains(out, "-dry-run") {
			t.Errorf("%s: code = %d, out = %q", arg, code, out)
		}
	}
	for action, flag := range map[string]string{"init": "-check-workflows", "doctor": "-config"} {
		code, out, _ := run(t, t.TempDir(), nil, action, "--help")
		if code != 0 || !strings.Contains(out, "usage: merge-queue "+action) || !strings.Contains(out, flag) {
			t.Errorf("%s --help: code = %d, out = %q", action, code, out)
		}
		if code, _, stderr := run(t, t.TempDir(), nil, action, "extra"); code != 2 || !strings.Contains(stderr, "unexpected arguments") {
			t.Errorf("%s extra: code = %d, stderr = %q", action, code, stderr)
		}
		if code, _, stderr := run(t, t.TempDir(), nil, action, "--nope"); code != 2 || !strings.Contains(stderr, "usage: merge-queue "+action) {
			t.Errorf("%s --nope: code = %d, stderr = %q", action, code, stderr)
		}
	}
}

// init writes a setup the action's own check passes, for the repository it
// is run in: its default branch, its pull request workflows, this release.
func TestInitWritesASetupThatPassesTheCheck(t *testing.T) {
	_, remote, env := checkout(t)
	dir := remote.Clone

	code, out, stderr := run(t, dir, env, "init", "--dry-run")
	if code != 0 || !strings.Contains(out, "Would write "+configFile) || !strings.Contains(out, "Would write "+workflowFile) ||
		!strings.HasSuffix(out, "Nothing was written. Run `merge-queue init` to write what is shown.\n") {
		t.Fatalf("code = %d, out = %q, stderr = %q", code, out, stderr)
	}
	for _, name := range []string{configFile, workflowFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Fatalf("a dry run wrote %s", name)
		}
	}

	code, out, stderr = run(t, dir, env, "init")
	if code != 0 || !strings.Contains(out, "Wrote "+configFile) || !strings.Contains(out, "Wrote "+workflowFile) ||
		strings.Contains(out, "Warning") {
		t.Fatalf("code = %d, out = %q, stderr = %q", code, out, stderr)
	}
	for _, want := range []string{"merge them into main yourself", "gh secret set MERGE_QUEUE_TOKEN --repo o/r",
		"merge-queue doctor", "gh label create ready-to-merge --repo o/r"} {
		if !strings.Contains(out, want) {
			t.Errorf("the next steps do not say %q:\n%s", want, out)
		}
	}
	if text := read(t, dir, configFile); !strings.Contains(text, "base = \"main\"\n") ||
		!strings.Contains(text, "workflows = [\"ci.yml\"]\n") {
		t.Errorf("the configuration:\n%s", text)
	}
	workflow := read(t, dir, workflowFile)
	for _, want := range []string{"uses: kensac/merge-queue@" + releaseCommit + " # v9.9.9", "workflows: [CI]", "'*/5 * * * *'"} {
		if !strings.Contains(workflow, want) {
			t.Errorf("the workflow does not say %q", want)
		}
	}
	checking := map[string]string{"GITHUB_WORKFLOW_REF": "o/r/" + workflowFile + "@refs/heads/main"}
	if code, out, _ := run(t, dir, checking, "check-setup"); code != 0 {
		t.Fatalf("check-setup: code = %d, out = %q", code, out)
	}

	// A second init keeps what is there; --force writes it again.
	if err := os.WriteFile(filepath.Join(dir, workflowFile), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = run(t, dir, env, "init")
	if code != 0 || !strings.Contains(out, "Kept "+configFile) || !strings.Contains(out, "Kept "+workflowFile) ||
		read(t, dir, workflowFile) != "mine\n" {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	if !strings.Contains(out, "Warning: "+workflowFile) {
		t.Errorf("a kept workflow that disagrees with the configuration is not warned of:\n%s", out)
	}
	if code, _, stderr = run(t, dir, env, "init", "--base", "trunk"); code != 1 || !strings.Contains(stderr, "are for a new configuration") {
		t.Fatalf("code = %d, stderr = %q", code, stderr)
	}
	if code, out, _ = run(t, dir, env, "init", "--force"); code != 0 || read(t, dir, workflowFile) != workflow {
		t.Fatalf("code = %d, out = %q", code, out)
	}
}

func TestInitTakesTheBaseAndTheCheckWorkflowsFromFlagsOnAPrivateRepository(t *testing.T) {
	gh, remote, env := checkout(t)
	gh.Setup.Private = true
	dir := remote.Clone
	if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "lint.yml"), []byte("on: push\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := run(t, dir, env, "init", "--base", "release", "--check-workflows", "ci.yml, lint.yml")
	if code != 0 {
		t.Fatalf("code = %d, out = %q, stderr = %q", code, out, stderr)
	}
	if text := read(t, dir, configFile); !strings.Contains(text, "base = \"release\"\n") ||
		!strings.Contains(text, "workflows = [\"ci.yml\", \"lint.yml\"]\n") {
		t.Errorf("the configuration:\n%s", text)
	}
	// A private repository pays for each scheduled run, so it is scheduled hourly.
	workflow := read(t, dir, workflowFile)
	for _, want := range []string{"workflows: [CI, '.github/workflows/lint.yml']", "- cron: '0 * * * *'"} {
		if !strings.Contains(workflow, want) {
			t.Errorf("the workflow does not say %q", want)
		}
	}
}

// A repository already running the queue from a workflow of another name is
// not given a second one.
func TestInitKeepsAWorkflowOfAnotherNameThatRunsTheQueue(t *testing.T) {
	_, remote, env := checkout(t)
	dir := remote.Clone
	if code, out, stderr := run(t, dir, env, "init"); code != 0 {
		t.Fatalf("code = %d, out = %q, stderr = %q", code, out, stderr)
	}
	const other = ".github/workflows/queue.yml"
	if err := os.Rename(filepath.Join(dir, workflowFile), filepath.Join(dir, other)); err != nil {
		t.Fatal(err)
	}
	// A label a shell would split is quoted in the command that creates it.
	for _, name := range []string{configFile, other} {
		text := strings.NewReplacer(`"ready-to-merge"`, `"queue me"`, `'ready-to-merge'`, `'queue me'`).Replace(read(t, dir, name))
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	code, out, _ := run(t, dir, env, "init")
	if code != 0 || !strings.Contains(out, "Kept "+other) || strings.Contains(out, "Warning") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	if err := os.Remove(filepath.Join(dir, other)); err != nil {
		t.Fatal(err)
	}
	if code, out, _ = run(t, dir, env, "init"); code != 0 || !strings.Contains(out, "Wrote "+workflowFile) ||
		!strings.Contains(out, "gh label create 'queue me' --repo o/r") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
}

func TestInitPinsTheLatestReleaseFromABuildThatIsNotOne(t *testing.T) {
	gh, remote, env := checkout(t)
	gh.Setup.Releases = map[string]string{"v3.0.0": releaseCommit}
	gh.Setup.LatestRelease = "v3.0.0"
	code, out, stderr := runDev(remote.Clone, env, "init")
	if code != 0 || !strings.Contains(read(t, remote.Clone, workflowFile), "@"+releaseCommit+" # v3.0.0") {
		t.Fatalf("code = %d, out = %q, stderr = %q", code, out, stderr)
	}
}

func TestInitPinsByTagAndSaysSoWhenTheCommitCannotBeRead(t *testing.T) {
	gh, remote, env := checkout(t)
	gh.Setup.Releases = nil
	code, out, _ := run(t, remote.Clone, env, "init")
	if code != 0 || !strings.Contains(out, "Warning: the commit of kensac/merge-queue v9.9.9 could not be read") ||
		!strings.Contains(read(t, remote.Clone, workflowFile), "kensac/merge-queue@v9.9.9 # v9.9.9") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
}

func TestInitSaysWhatStopsIt(t *testing.T) {
	gh, remote, env := checkout(t)
	dir := remote.Clone
	if code, _, stderr := run(t, t.TempDir(), env, "init"); code != 1 || !strings.Contains(stderr, "not the root of a git checkout") {
		t.Errorf("outside a checkout: code = %d, stderr = %q", code, stderr)
	}
	if code, _, stderr := run(t, dir, env, "init", "--check-workflows", "missing.yml"); code != 1 ||
		!strings.Contains(stderr, "[checks] workflows names missing.yml") {
		t.Errorf("a missing check workflow: code = %d, stderr = %q", code, stderr)
	}
	if code, _, stderr := runDev(dir, env, "init"); code != 1 || !strings.Contains(stderr, "finding the latest release") {
		t.Errorf("no release to pin: code = %d, stderr = %q", code, stderr)
	}
	if err := os.Remove(filepath.Join(dir, ".github", "workflows", "ci.yml")); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(t, dir, env, "init"); code != 1 || !strings.Contains(stderr, "--check-workflows ci.yml") {
		t.Errorf("no pull request workflow: code = %d, stderr = %q", code, stderr)
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(configFile)), []byte("[queue]\ntypo = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run(t, dir, env, "init"); code != 1 || !strings.Contains(stderr, "write it again with --force") {
		t.Errorf("an unreadable configuration: code = %d, stderr = %q", code, stderr)
	}
	gh.RefusedTokens = map[string]int{"t": 401}
	if code, _, stderr := run(t, dir, env, "init", "--force"); code != 1 || !strings.Contains(stderr, "reading o/r") {
		t.Errorf("a refused token: code = %d, stderr = %q", code, stderr)
	}
}

// ready is a checkout whose setup init wrote and someone merged, on a
// repository with everything else the queue needs.
func ready(t *testing.T) (*fakegithub.Fake, *testutil.Remote, map[string]string) {
	t.Helper()
	gh, remote, env := checkout(t)
	if code, out, stderr := run(t, remote.Clone, env, "init"); code != 0 {
		t.Fatalf("init: code = %d, out = %q, stderr = %q", code, out, stderr)
	}
	remote.Advance(map[string]string{
		configFile: read(t, remote.Clone, configFile), workflowFile: read(t, remote.Clone, workflowFile),
	})
	gh.Protection = []string{"test", "lint"}
	gh.Setup.Secrets = []string{"MERGE_QUEUE_TOKEN"}
	gh.Setup.Policies = []fakegithub.Policy{
		{Name: "off", Enforcement: "disabled", AllowedEvents: []string{"push"}},
		{Name: "elsewhere", Enforcement: "active", Include: []string{".github/workflows/other.yml"}, AllowedEvents: []string{"push"}},
		{Name: "queue", Enforcement: "active", Include: []string{workflowFile}, AllowedEvents: []string{
			"pull_request_target", "issue_comment", "issues", "workflow_run", "schedule", "workflow_dispatch"}},
	}
	return gh, remote, env
}

func TestDoctorFindsNothingWrongWithACompleteSetup(t *testing.T) {
	_, remote, env := ready(t)
	code, out, stderr := run(t, remote.Clone, env, "doctor")
	if code != 0 || !strings.HasSuffix(out, "\nEverything the queue needs is in place.\n") || stderr != "" {
		t.Fatalf("code = %d, out = %q, stderr = %q", code, out, stderr)
	}
	for _, want := range []string{
		"ok       " + configFile + " loads",
		"ok       " + workflowFile + " agrees with the configuration",
		"ok       the base branch main exists",
		"ok       a batch lands on main when these checks pass: lint, test",
		"ok       " + workflowFile + " is on main",
		"ok       Actions is on and may run kensac/merge-queue",
		"ok       an Actions policy allows " + workflowFile + " its events",
		"ok       the secret MERGE_QUEUE_TOKEN, which opens batch pull requests, is set",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "why:") || strings.Contains(out, "fix:") {
		t.Errorf("doctor explains what is fine:\n%s", out)
	}
}

// Each thing a new repository lacks is named with why it matters and the
// command or the page that fixes it.
func TestDoctorNamesEachProblemWithItsFix(t *testing.T) {
	gh, remote, env := checkout(t)
	dir := remote.Clone
	code, out, _ := run(t, dir, env, "doctor")
	if code != 1 || !strings.Contains(out, "problem  "+configFile) || !strings.Contains(out, "fix: write one for this repository with `merge-queue init`") {
		t.Fatalf("before init: code = %d, out = %q", code, out)
	}
	if code, out, stderr := run(t, dir, env, "init"); code != 0 {
		t.Fatalf("init: code = %d, out = %q, stderr = %q", code, out, stderr)
	}
	code, out, _ = run(t, dir, env, "doctor")
	if code != 1 || !strings.HasSuffix(out, "\n2 problems to fix, 2 warnings.\n") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	for _, want := range []string{
		"problem  no required check was found for main",
		"fix: require status checks on main with a ruleset at https://github.com/o/r/settings/rules",
		"problem  " + workflowFile + " is not on main yet",
		"fix: commit it with the configuration and merge them into main yourself",
		"warning  no Actions policy allows " + workflowFile + " to run on pull_request_target",
		"why: GitHub blocks pull_request_target on a public repository",
		`"allowed_events":["pull_request_target","issue_comment","issues","workflow_run","schedule","workflow_dispatch"]`,
		"| gh api -X POST repos/o/r/actions/policies --input -",
		"warning  the secret MERGE_QUEUE_TOKEN is not set",
		"`gh secret set MERGE_QUEUE_TOKEN --repo o/r`",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}

	// A policy that leaves out an event the workflow uses, Actions limited to
	// selected actions, and a base that is not a branch.
	gh.Setup.Policies = []fakegithub.Policy{{Name: "queue", Enforcement: "active", AllowedEvents: []string{"pull_request_target", "schedule"}}}
	gh.Setup.AllowedActions = "selected"
	text := strings.Replace(read(t, dir, configFile), `base = "main"`, `base = "trunk"`, 1)
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(configFile)), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	_, out, _ = run(t, dir, env, "doctor")
	for _, want := range []string{
		`problem  [queue] base is "trunk", and o/r has no such branch`,
		`fix: set [queue] base = "main"`,
		"warning  Actions may only run selected actions",
		"does not allow issue_comment, issues, workflow_run, workflow_dispatch, which it triggers on",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
	for setting, want := range map[string]string{
		"local_only": "problem  Actions may only run actions of this repository's owner",
		"disabled":   "problem  Actions is off for this repository",
	} {
		gh.Setup.AllowedActions, gh.Setup.ActionsDisabled = setting, setting == "disabled"
		if _, out, _ = run(t, dir, env, "doctor"); !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
}

func TestDoctorSaysWhatItCouldNotCheck(t *testing.T) {
	gh, remote, env := ready(t)
	gh.Setup.Unreadable = true
	code, out, _ := run(t, remote.Clone, env, "doctor")
	if code != 0 || !strings.HasSuffix(out, "\nNo problem found. 0 warnings, and 3 things could not be checked (see each note).\n") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	for _, want := range []string{
		"note     the Actions settings could not be read with this token",
		"note     the Actions policies could not be read",
		"note     the secret MERGE_QUEUE_TOKEN could not be read with this token",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor does not say %q:\n%s", want, out)
		}
	}
	// A private repository needs no policy, and a token GitHub refuses reads nothing.
	gh.Setup.Unreadable, gh.Setup.Private, gh.Setup.Policies = false, true, nil
	if code, out, _ = run(t, remote.Clone, env, "doctor"); code != 0 || strings.Contains(out, "policy") {
		t.Fatalf("private: code = %d, out = %q", code, out)
	}
	gh.RefusedTokens = map[string]int{"t": 401}
	if code, out, _ = run(t, remote.Clone, env, "doctor"); code != 1 || !strings.Contains(out, "problem  reading o/r") ||
		!strings.Contains(out, "`gh auth status`") {
		t.Fatalf("refused: code = %d, out = %q", code, out)
	}
}

func TestDoctorChecksTheCheckoutsWiring(t *testing.T) {
	_, remote, env := ready(t)
	dir := remote.Clone
	workflow := read(t, dir, workflowFile)
	broken := strings.Replace(workflow, "pull-request-token: ${{ secrets.MERGE_QUEUE_TOKEN }}\n", "", 1)
	broken = strings.ReplaceAll(broken, "'ready-to-merge:hotfix'", "'another'")
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(workflowFile)), []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ := run(t, dir, env, "doctor")
	if code != 1 || !strings.Contains(out, "problem  "+workflowFile+" does not filter events by 'ready-to-merge:hotfix'") ||
		!strings.Contains(out, "warning  the workflow passes the action no pull-request-token") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	// A check workflow renamed after the setup was written no longer starts a reconcile.
	renamed := strings.Replace(workflow, "workflows: [CI]", "workflows: [Build]", 1)
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(workflowFile)), []byte(renamed), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = run(t, dir, env, "doctor")
	if code != 0 || !strings.Contains(out, "warning  "+workflowFile+" does not run when CI (ci.yml, in [checks] workflows) completes") ||
		!strings.Contains(out, "fix: name \"CI\" under `workflow_run: workflows:`") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(workflowFile))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, ".github", "workflows", "ci.yml")); err != nil {
		t.Fatal(err)
	}
	code, out, _ = run(t, dir, env, "doctor")
	if code != 1 || !strings.Contains(out, "problem  no workflow in .github/workflows runs the queue") ||
		!strings.Contains(out, "problem  .github/workflows/ci.yml") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
}

// What opens batch pull requests need not be the repository's own secret,
// and a policy that excludes the queue's workflow allows it nothing.
func TestDoctorReadsWhereTheTokenComesFromAndWhatAPolicyExcludes(t *testing.T) {
	gh, remote, env := ready(t)
	dir := remote.Clone
	gh.Setup.Secrets, gh.Setup.OrganizationSecrets = nil, []string{"OTHER", "MERGE_QUEUE_TOKEN"}
	gh.Setup.Policies[2].Include, gh.Setup.Policies[2].Exclude = nil, []string{".github/workflows/merge-*.yml"}
	code, out, _ := run(t, dir, env, "doctor")
	if code != 0 || !strings.Contains(out, "ok       the organisation's secret MERGE_QUEUE_TOKEN") ||
		!strings.Contains(out, "warning  no Actions policy allows "+workflowFile) ||
		!strings.HasSuffix(out, "\nThe queue can run. 1 warning.\n") {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	text := strings.Replace(read(t, dir, workflowFile), "secrets.MERGE_QUEUE_TOKEN", "steps.app.outputs.token", 1)
	if err := os.WriteFile(filepath.Join(dir, workflowFile), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, out, _ = run(t, dir, env, "doctor"); !strings.Contains(out, "ok       the workflow passes the action a pull-request-token") {
		t.Fatalf("out = %q", out)
	}
}
