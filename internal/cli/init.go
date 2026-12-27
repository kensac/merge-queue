package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
	"github.com/kensac/merge-queue/v2/internal/setupcheck"
)

const examplesOfUse = `
examples:
  merge-queue init --dry-run     print the two files init would write for this repository
  merge-queue init               write them
  merge-queue doctor             check everything the queue needs, with a fix for each problem
  merge-queue run --dry-run      log what a reconcile would do, and do none of it
  merge-queue run --dry-run --assume-labelled 12,15
                                 the same, as if pull requests 12 and 15 were queued

init, doctor and run are for a person: run them from the root of a checkout of
the repository the queue merges for, signed in with ` + "`gh auth login`" + ` or with
GITHUB_TOKEN set. event, command and check-setup are what the action runs.
`

const initUsage = `usage: merge-queue init [flags]

Writes what a repository needs to run the queue, from the root of its checkout:

  ` + config.DefaultPath + `             the configuration
  ` + setupcheck.Workflows + `/` + setupcheck.QueueWorkflow + `    the workflow that runs the queue

Both are the documented examples with this repository's names in them: its
default branch as the base, the workflows that run on its pull requests as the
ones producing the required checks, and the action pinned to this release by
commit. A file that exists is kept as it is; --force writes it again. A
workflow of another name that already runs the queue counts as the second.

flags:
`

// defaultServer is where GitHub's pages are when GITHUB_SERVER_URL does not say.
const defaultServer = "https://github.com"

// pullRequestTokenSecret is the secret the example workflow passes as the
// action's pull-request-token.
const pullRequestTokenSecret = "MERGE_QUEUE_TOKEN"

// onboarding runs the actions a person sets a repository up with, and help.
// handled is false for every other action.
func onboarding(ctx context.Context, args []string, env Env) (code int, handled bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		// parse prints the usage and the flags when asked for help.
		_, _ = parse([]string{"run", "--help"}, env.Stdout)
		_, _ = io.WriteString(env.Stdout, examplesOfUse)
		return 0, true
	case "init", "doctor":
	default:
		return 0, false
	}
	if env.Dir == "" {
		dir, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(env.Stderr, "Error: %v\n", err)
			return 1, true
		}
		env.Dir = dir
	}
	if args[0] == "doctor" {
		return doctor(ctx, args[1:], env), true
	}
	return initialise(ctx, args[1:], env), true
}

type initOptions struct {
	dryRun, force bool
	base          string
	// checkWorkflows is --check-workflows: workflow files, comma-separated.
	checkWorkflows string
}

// parseFlags parses an action's own flags. asked is true when the usage was
// asked for and printed, which is not an error.
func parseFlags(flags *flag.FlagSet, usage string, args []string, env Env) (asked bool, err error) {
	flags.SetOutput(env.Stderr)
	flags.Usage = func() {
		_, _ = io.WriteString(flags.Output(), usage)
		flags.PrintDefaults()
	}
	if len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
		flags.SetOutput(env.Stdout)
		flags.Usage()
		return true, nil
	}
	if err := flags.Parse(args); err != nil {
		return false, fmt.Errorf("%s: %w", flags.Name(), err)
	}
	if flags.NArg() > 0 {
		return false, fmt.Errorf("%s: unexpected arguments: %s", flags.Name(), strings.Join(flags.Args(), " "))
	}
	return false, nil
}

func initialise(ctx context.Context, args []string, env Env) int {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	var o initOptions
	flags.BoolVar(&o.dryRun, "dry-run", false, "print the files instead of writing them")
	flags.BoolVar(&o.force, "force", false, "write a file again even if it exists")
	flags.StringVar(&o.base, "base", "", "the branch the queue lands on (default: the repository's default branch)")
	flags.StringVar(&o.checkWorkflows, "check-workflows", "",
		"the workflow files that produce the required checks, as ci.yml,lint.yml "+
			"(default: every workflow in "+setupcheck.Workflows+" that runs on pull_request)")
	asked, err := parseFlags(flags, initUsage, args, env)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(env.Stderr, "Error: %v\n", err)
		}
		return 2
	}
	if asked {
		return 0
	}
	if err := writeSetup(ctx, o, env); err != nil {
		fmt.Fprintf(env.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

// connect is a client for the repository of the checkout, with the token of
// the environment or of `gh`.
func connect(ctx context.Context, env Env) (*githubapi.Client, error) {
	repository, err := repositoryName(ctx, env)
	if err != nil {
		return nil, err
	}
	token, err := tokenOf(ctx, env)
	if err != nil {
		return nil, err
	}
	return githubapi.New(token, repository, env.Getenv("GITHUB_API_URL")), nil
}

// repositoryFacts is what GitHub says of a repository that its setup depends on.
type repositoryFacts struct {
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
}

func readFacts(ctx context.Context, client *githubapi.Client) (repositoryFacts, error) {
	var facts repositoryFacts
	if err := client.Get(ctx, client.Repo(""), &facts); err != nil {
		return facts, fmt.Errorf("reading %s: %w", client.Repository, err)
	}
	return facts, nil
}

// server is the root of GitHub's pages for the repository.
func server(env Env) string {
	if url := strings.TrimRight(env.Getenv("GITHUB_SERVER_URL"), "/"); url != "" {
		return url
	}
	return defaultServer
}

// released matches the version of a release build: a pre-release, a build
// between releases or a local build pins the latest release instead.
var released = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

// releasePin is the action at this binary's release, by commit. warning says
// so when only the tag could be found.
func releasePin(ctx context.Context, client *githubapi.Client, version string) (pin setupcheck.Pin, warning string, err error) {
	action := "/repos/" + setupcheck.Action
	if !released.MatchString(version) {
		var latest struct {
			TagName string `json:"tag_name"`
		}
		if err := client.Get(ctx, action+"/releases/latest", &latest); err != nil || latest.TagName == "" {
			return pin, "", fmt.Errorf("finding the latest release of %s to pin the workflow to: %w", setupcheck.Action,
				errors.Join(err, errors.New("run init from a released version of merge-queue")))
		}
		version = latest.TagName
	}
	var commit struct {
		SHA string `json:"sha"`
	}
	if err := client.Get(ctx, action+"/commits/"+githubapi.Quote(version), &commit); err != nil || commit.SHA == "" {
		return setupcheck.Pin{Ref: version, Version: version}, fmt.Sprintf(
			"the commit of %s %s could not be read, so the workflow pins the action by tag: "+
				"replace the tag in its `uses:` lines with the release's commit", setupcheck.Action, version), nil
	}
	return setupcheck.Pin{Ref: commit.SHA, Version: version}, "", nil
}

// setupFile is one of the files init writes.
type setupFile struct {
	// name is its path in the checkout, with slashes.
	name string
	// text is what to write; "" when the file exists and is kept.
	text string
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// writeSetup is init: it works out both files, then prints or writes them.
func writeSetup(ctx context.Context, o initOptions, env Env) error {
	if !exists(filepath.Join(env.Dir, ".git")) {
		return fmt.Errorf("%s is not the root of a git checkout: run init from the root of a checkout of the "+
			"repository the queue will merge for", env.Dir)
	}
	client, err := connect(ctx, env)
	if err != nil {
		return err
	}
	facts, err := readFacts(ctx, client)
	if err != nil {
		return err
	}
	// Always where the action looks by default: the workflow init writes
	// passes the action no `config:`.
	configuration := setupFile{name: config.DefaultPath}
	configPath := filepath.Join(env.Dir, filepath.FromSlash(config.DefaultPath))
	var c config.Config
	if exists(configPath) && !o.force {
		if o.base != "" || o.checkWorkflows != "" {
			return fmt.Errorf("--base and --check-workflows are for a new configuration, and %s exists: "+
				"edit it, or write it again with --force", configuration.name)
		}
		if c, err = config.Load(configPath); err != nil {
			return fmt.Errorf("%s exists and the queue cannot run with it: %w (fix it, or write it again with --force)",
				configuration.name, err)
		}
	} else {
		if configuration.text, err = newConfiguration(o, env.Dir, facts.DefaultBranch); err != nil {
			return err
		}
		if c, err = config.ParseTOML(configuration.text); err != nil {
			return fmt.Errorf("the configuration init would write is refused: %w", err)
		}
	}
	workflow := setupFile{name: setupcheck.Workflows + "/" + setupcheck.QueueWorkflow}
	if !exists(filepath.Join(env.Dir, filepath.FromSlash(workflow.name))) {
		// A second workflow running the queue would only double its runs.
		running, err := setupcheck.ReconcileWorkflows(env.Dir)
		if err != nil {
			return err
		}
		if len(running) > 0 {
			workflow.name = setupcheck.Workflows + "/" + running[0]
		}
	}
	workflowPath := filepath.Join(env.Dir, filepath.FromSlash(workflow.name))
	var warning string
	if !exists(workflowPath) || o.force {
		names := make([]string, len(c.CheckWorkflows))
		for i, file := range c.CheckWorkflows {
			if names[i], err = setupcheck.WorkflowName(env.Dir, file); err != nil {
				return fmt.Errorf("[checks] workflows names %s: %w", file, err)
			}
		}
		var pin setupcheck.Pin
		if pin, warning, err = releasePin(ctx, client, env.Version); err != nil {
			return err
		}
		// A private repository pays for every scheduled run.
		if workflow.text, err = setupcheck.Workflow(&c, names, facts.Private, pin); err != nil {
			return err
		}
	}
	files := []setupFile{configuration, workflow}
	for i, file := range files {
		path := []string{configPath, workflowPath}[i]
		switch {
		case file.text == "":
			fmt.Fprintf(env.Stdout, "Kept %s, which exists (--force writes it again).\n", file.name)
		case o.dryRun:
			fmt.Fprintf(env.Stdout, "Would write %s:\n\n%s\n", file.name, file.text)
		default:
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // a checkout's own directories
				return fmt.Errorf("writing %s: %w", file.name, err)
			}
			if err := os.WriteFile(path, []byte(file.text), 0o644); err != nil { //nolint:gosec // a checkout's own files
				return fmt.Errorf("writing %s: %w", file.name, err)
			}
			fmt.Fprintf(env.Stdout, "Wrote %s.\n", file.name)
		}
	}
	if warning != "" {
		fmt.Fprintf(env.Stdout, "Warning: %s.\n", warning)
	}
	kept := configuration.text == "" && workflow.text == ""
	if o.dryRun && !kept {
		fmt.Fprintln(env.Stdout, "Nothing was written. Run `merge-queue init` to write what is shown.")
		return nil
	}
	// What is in the checkout now is what will run: say so if it disagrees.
	for _, problem := range setupcheck.Problems(env.Dir, &c, workflowPath) {
		fmt.Fprintf(env.Stdout, "Warning: %s.\n", problem)
	}
	if kept {
		fmt.Fprintln(env.Stdout, "Nothing to write. `merge-queue doctor` checks the setup that is here.")
		return nil
	}
	fmt.Fprint(env.Stdout, nextSteps(&c, client.Repository, facts, server(env)))
	return nil
}

// newConfiguration is the configuration for a repository that has none.
func newConfiguration(o initOptions, root, defaultBranch string) (string, error) {
	base := o.base
	if base == "" {
		base = defaultBranch
	}
	var workflows []string
	for name := range strings.SplitSeq(o.checkWorkflows, ",") {
		if name = strings.TrimSpace(name); name != "" {
			workflows = append(workflows, name)
		}
	}
	if len(workflows) == 0 {
		var err error
		if workflows, err = setupcheck.PullRequestWorkflows(root); err != nil {
			return "", err
		}
	}
	if len(workflows) == 0 {
		return "", fmt.Errorf("no workflow in %s runs on pull_request, and the queue lands a batch when the "+
			"checks of such workflows pass: add one, or name the workflows that produce your required checks "+
			"with --check-workflows ci.yml", setupcheck.Workflows)
	}
	return setupcheck.Configuration(base, workflows), nil
}

// nextSteps is what is left for a person to do once the files are written.
func nextSteps(c *config.Config, repository string, facts repositoryFacts, server string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\nThe queue lands on %s when a batch's required checks pass. [checks] workflows names the "+
		"%s that\nrun them (%s): keep in it only those that report a required check.\n\nNext:\n",
		c.Base, plural(len(c.CheckWorkflows), "workflow", "workflows"), strings.Join(c.CheckWorkflows, ", "))
	fmt.Fprintf(&b, "  1. Commit both files and merge them into %s yourself. The queue cannot land a change\n"+
		"     to %s, and its workflow runs only once it is on the default branch.\n",
		facts.DefaultBranch, setupcheck.Workflows)
	fmt.Fprintf(&b, "  2. Optional: let the queue open each batch's pull request. Create a fine-grained token for\n"+
		"     %s with \"Pull requests: Read and write\" and nothing else at\n"+
		"     %s/settings/personal-access-tokens/new, then store it:\n"+
		"       gh secret set %s --repo %s\n"+
		"     Without it the run log names each batch that needs a pull request, for someone to open.\n",
		repository, server, pullRequestTokenSecret, repository)
	b.WriteString("  3. Check that everything the queue needs is in place:\n       merge-queue doctor\n")
	fmt.Fprintf(&b, "  4. Label a pull request '%s'. The queue creates the label on its first run; to have it\n"+
		"     before then:\n       gh label create %s --repo %s\n", c.QueueLabel, shellWord(string(c.QueueLabel)), repository)
	return b.String()
}

// plainWord is a word a shell reads as it is.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:-]+$`)

// shellWord writes a string as one word of a shell command.
func shellWord(value string) string {
	if plainWord.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func plural(count int, one, many string) string {
	if count == 1 {
		return one
	}
	return many
}
