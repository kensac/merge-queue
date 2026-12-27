// Package cli is the merge-queue command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/executor"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/lanecommand"
	"github.com/kensac/merge-queue/v2/internal/notify"
	"github.com/kensac/merge-queue/v2/internal/setupcheck"
	"github.com/kensac/merge-queue/v2/internal/statestore"
)

// Env is what the command line reads from its process; tests replace it.
type Env struct {
	Getenv  func(string) string
	Stdout  io.Writer
	Stderr  io.Writer
	Version string
	// Dir is the working directory; "" is the process's.
	Dir   string
	Clock executor.Clock
}

const usage = `usage: merge-queue <action> [flags]

actions:
  init         write this repository's configuration and the workflow that
               runs the queue
  doctor       check everything the queue needs, and say how to fix what is
               wrong
  help         print this, with examples
  run          reconcile once
  event        reconcile for an Actions event
  command      apply the /queue command in an issue_comment event, or the
               boxes ticked on the dashboard issue in an issues event
  check-setup  check the calling repository's wiring
  version      print the version

flags:
`

// maxWatchMinutes is the first --watch-minutes a time.Duration cannot hold
// (about 292 years). A watch that long or longer, or one that is not a
// number, would overflow into a deadline already past, and every run would
// hand over to the next at once.
const maxWatchMinutes = float64(math.MaxInt64) / float64(time.Minute)

type options struct {
	action string
	dryRun bool
	config string
	// assumeLabelled are --assume-labelled's pull requests.
	assumeLabelled map[domain.PullRequestNumber]bool
	watchMinutes   float64
	// reconcileWorkflow is the workflow a command dispatches; "" is the
	// calling one.
	reconcileWorkflow string
}

func parse(args []string, stderr io.Writer) (options, error) {
	flags := flag.NewFlagSet("merge-queue", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o options
	flags.BoolVar(&o.dryRun, "dry-run", false, "log every write instead of making it")
	flags.StringVar(&o.config, "config", config.DefaultPath, "the configuration, relative to the checkout")
	var assumeLabelled string
	flags.StringVar(&assumeLabelled, "assume-labelled", "",
		"with --dry-run: plan as if these pull requests (N,N) carried the queue label")
	flags.StringVar(&o.reconcileWorkflow, "reconcile-workflow", "",
		"with command: the workflow file to dispatch to reconcile (default: the calling workflow)")
	flags.Float64Var(&o.watchMinutes, "watch-minutes", 0,
		"keep reconciling while a batch is in flight, for up to this long")
	flags.Usage = func() {
		_, _ = io.WriteString(stderr, usage)
		flags.PrintDefaults()
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		flags.Usage()
		return o, errors.New("an action is required")
	}
	o.action = args[0]
	switch o.action {
	case "run", "event", "command", "check-setup", "version":
	default:
		flags.Usage()
		return o, fmt.Errorf("unknown action %q", o.action)
	}
	if err := flags.Parse(args[1:]); err != nil {
		return o, fmt.Errorf("%s: %w", o.action, err)
	}
	if flags.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if assumeLabelled != "" && !o.dryRun {
		return o, errors.New("--assume-labelled only makes sense with --dry-run")
	}
	var err error
	if o.assumeLabelled, err = pullRequestNumbers(assumeLabelled); err != nil {
		return o, fmt.Errorf("--assume-labelled: %w", err)
	}
	if o.watchMinutes < 0 {
		return o, errors.New("--watch-minutes must not be negative")
	}
	// The flag package reads "NaN" and "Inf" as numbers; infinity is past
	// the maximum too.
	if math.IsNaN(o.watchMinutes) || o.watchMinutes >= maxWatchMinutes {
		return o, fmt.Errorf("--watch-minutes: %v is not a time the queue can watch for", o.watchMinutes)
	}
	return o, nil
}

// pullRequestNumbers reads a list of pull request numbers (N,N), allowing
// spaces and empty parts.
func pullRequestNumbers(list string) (map[domain.PullRequestNumber]bool, error) {
	numbers := map[domain.PullRequestNumber]bool{}
	for part := range strings.SplitSeq(list, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		// GitHub numbers pull requests from one.
		number, err := strconv.Atoi(part)
		if err != nil || number < 1 {
			return nil, fmt.Errorf("%q is not a pull request number", part)
		}
		numbers[domain.PullRequestNumber(number)] = true
	}
	return numbers, nil
}

// Main runs the command line and returns the exit code.
func Main(ctx context.Context, args []string, env Env) int {
	// Everything printed goes to the run log, where the runner looks for
	// workflow commands.
	env.Stdout, env.Stderr = commandFree{env.Stdout}, commandFree{env.Stderr}
	slog.SetDefault(slog.New(slog.NewTextHandler(env.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if code, handled := onboarding(ctx, args, env); handled {
		return code
	}
	o, err := parse(args, env.Stderr)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(env.Stderr, "Error: %v\n", err)
		}
		return 2
	}
	if env.Dir == "" {
		if env.Dir, err = os.Getwd(); err != nil {
			fmt.Fprintf(env.Stderr, "Error: %v\n", err)
			return 1
		}
	}
	if env.Clock == nil {
		env.Clock = executor.WallClock{}
	}
	switch o.action {
	case "version":
		fmt.Fprintln(env.Stdout, env.Version)
		return 0
	case "check-setup":
		return checkSetup(o, env)
	}
	built, err := build(ctx, o, env)
	if err != nil {
		fmt.Fprintf(env.Stderr, "Error: %v\n", err)
		return 1
	}
	eventName := env.Getenv("GITHUB_EVENT_NAME")
	if o.action == "command" {
		workflow := o.reconcileWorkflow
		if workflow == "" {
			workflow = workflowName(env)
		}
		return command(ctx, built, env, eventName, workflow)
	}
	if o.action == "event" && eventName == "issue_comment" {
		slog.Warn("comment commands are applied by `command` in a job outside the queue's " +
			"concurrency group; this invocation only reconciles")
	}
	return reconcile(ctx, o, env, built)
}

func reconcile(ctx context.Context, o options, env Env, built *built) int {
	summary, closeSummary := summaryWriter(env)
	defer closeSummary()
	failed := built.executor.ReconcileAndReport(ctx, env.Stdout, summary)
	if o.watchMinutes == 0 || o.dryRun {
		return code(failed)
	}
	deadline := env.Clock.Now().Add(time.Duration(o.watchMinutes * float64(time.Minute)))
	for {
		inFlight, err := built.executor.BatchInFlight(ctx)
		if err != nil {
			slog.Error("watching the queue", "error", err)
			return 1
		}
		if !inFlight {
			return code(failed)
		}
		if !env.Clock.Now().Before(deadline) {
			break
		}
		if err := built.executor.WaitForBatchVerdict(ctx, deadline); err != nil {
			slog.Error("watching the batches", "error", err)
			return 1
		}
		failed = built.executor.ReconcileAndReport(ctx, env.Stdout, summary) || failed
	}
	// Out of time with a batch in flight: hand the watch to a fresh
	// reconcile before this job's timeout, so the queue never depends on the
	// schedule firing.
	if built.executor.MayLand {
		if err := built.executor.DispatchReconcile(ctx, workflowName(env)); err != nil {
			slog.Error("handing over to the next reconcile", "error", err)
			return 1
		}
	}
	return code(failed)
}

func code(failed bool) int {
	if failed {
		return 1
	}
	return 0
}

func summaryWriter(env Env) (io.Writer, func()) {
	path := env.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return nil, func() {}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // the runner's own file
	if err != nil {
		slog.Warn("cannot write the job summary", "error", err)
		return nil, func() {}
	}
	return file, func() { _ = file.Close() }
}

func command(ctx context.Context, built *built, env Env, eventName, workflow string) int {
	if eventName != "issue_comment" && eventName != "issues" {
		slog.Error("command handles issue_comment and issues events", "event", eventName)
		return 1
	}
	data, err := os.ReadFile(env.Getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		slog.Error("reading the event", "error", err)
		return 1
	}
	if eventName == "issues" {
		var event executor.IssueEvent
		if err := json.Unmarshal(data, &event); err != nil {
			slog.Error("reading the event", "error", err)
			return 1
		}
		if err := built.executor.ApplyDashboardEdit(ctx, event, workflow); err != nil {
			slog.Error("acting on the dashboard", "error", err)
			return 1
		}
		return 0
	}
	var event executor.CommentEvent
	if err := json.Unmarshal(data, &event); err != nil {
		slog.Error("reading the event", "error", err)
		return 1
	}
	err = built.executor.ApplyCommentCommand(ctx, event, built.config.CommandAssociations, workflow)
	if err != nil {
		slog.Error("applying the command", "error", err)
		return 1
	}
	return 0
}

func workflowName(env Env) string {
	path := calling(env)
	if path == "" {
		return ""
	}
	return filepath.Base(path)
}

func calling(env Env) string {
	return setupcheck.CallingWorkflowFrom(env.Dir, env.Getenv("GITHUB_WORKFLOW_REF"))
}

// loadConfig reads --config, which is relative to the checkout unless
// absolute. Its error names the file as the person gave it.
func loadConfig(o options, env Env) (config.Config, error) {
	path := o.config
	if !filepath.IsAbs(path) {
		path = filepath.Join(env.Dir, path)
	}
	c, err := config.Load(path)
	if err != nil {
		return c, fmt.Errorf("%s: %w", o.config, err)
	}
	return c, nil
}

func checkSetup(o options, env Env) int {
	c, err := loadConfig(o, env)
	if err != nil {
		fmt.Fprintf(env.Stdout, "Error: %v\n", err)
		return 1
	}
	found := setupcheck.Problems(env.Dir, &c, calling(env))
	for _, line := range found {
		fmt.Fprintf(env.Stdout, "Error: %s\n", line)
	}
	return code(len(found) > 0)
}

// built is an executor and the configuration it was built from.
type built struct {
	executor *executor.Executor
	config   *config.Config
}

// build makes the executor the configuration and the environment describe.
// ctx bounds the questions it asks `gh` when the environment names no token
// or repository.
func build(ctx context.Context, o options, env Env) (*built, error) {
	c, err := loadConfig(o, env)
	if err != nil {
		return nil, err
	}
	repository, err := repositoryName(ctx, env)
	if err != nil {
		return nil, err
	}
	token, err := tokenOf(ctx, env)
	if err != nil {
		return nil, err
	}
	// GITHUB_GRAPHQL_URL is where Actions says GraphQL is, which on GitHub
	// Enterprise Server is not under GITHUB_API_URL.
	apiURL, graphQLURL := env.Getenv("GITHUB_API_URL"), env.Getenv("GITHUB_GRAPHQL_URL")
	client := githubapi.New(token, repository, apiURL)
	client.GraphQLURL = graphQLURL
	onActions := env.Getenv("GITHUB_ACTIONS") == "true"
	// MERGE_QUEUE_TOKEN opens batch pull requests and nothing else: its
	// events start workflows, which the workflow token's do not. It has no
	// write access to contents, so it can never push to the base. On Actions
	// every push and every landing is the workflow token's. Off Actions the
	// token is a person's, which opens pull requests and pushes, and never
	// lands.
	pullRequestToken := env.Getenv("MERGE_QUEUE_TOKEN")
	pullRequestClient := client
	if pullRequestToken != "" {
		pullRequestClient = githubapi.New(pullRequestToken, repository, apiURL)
		pullRequestClient.GraphQLURL = graphQLURL
	}
	// A person's token starts workflows with its pushes, so nothing needs
	// dispatching after a landing; the workflow token's start none.
	c.LandingStartsWorkflows = !onActions
	planner, err := domain.NewPlanner(c.Settings)
	if err != nil {
		return nil, err
	}
	var notifier executor.Notifier
	if len(c.Notify) > 0 {
		notifier = notifierOf(&c, env, client.Repository)
	}
	return &built{config: &c, executor: &executor.Executor{
		Planner: planner,
		GitHub: &githubapi.Repository{
			Client: client, PullRequestClient: pullRequestClient,
			Settings: githubapi.RepositorySettings{
				Base: c.Base, QueueLabels: c.QueueLabels(), BatchBranchPrefix: c.BatchBranchPrefix,
				RequirementSources: c.RequirementSources, FallbackRequirements: c.FallbackRequirements,
				CheckWorkflows: c.CheckWorkflows, RunnerConcurrency: c.RunnerConcurrency,
				ConcurrentBatches: c.ConcurrentBatches, AssumeLabelled: o.assumeLabelled,
				ReadChangedFiles: c.NeedsChangedFiles(),
			},
		},
		Git:                 gitrepo.New(env.Dir, !onActions),
		Store:               &statestore.Branch{API: client, Branch: c.StateBranch, Path: c.StatePath},
		Clock:               env.Clock,
		Lanes:               lanecommand.Command{Command: c.LaneCommand, Dir: env.Dir},
		Notifier:            notifier,
		DryRun:              o.dryRun,
		MayLand:             onActions,
		CanOpenPullRequests: pullRequestToken != "" || !onActions,
	}}, nil
}

// notifierOf reads [notify]'s secrets from the environment the action step
// sets from repository secrets.
func notifierOf(c *config.Config, env Env, repository string) notify.Notifier {
	n := notify.Notifier{Repository: repository, Events: c.NotifyEvents}
	for _, kind := range notify.Kinds {
		variable, configured := c.Notify[kind]
		if !configured {
			continue
		}
		destination := notify.Destination{Kind: kind, Variable: variable, URL: env.Getenv(variable)}
		switch kind {
		case notify.Webhook:
			destination.SecretVariable, destination.Secret = c.NotifySecret, env.Getenv(c.NotifySecret)
		case notify.Ntfy:
			destination.TokenVariable, destination.Token = c.NotifyToken, env.Getenv(c.NotifyToken)
		}
		n.Destinations = append(n.Destinations, destination)
	}
	return n
}

func tokenOf(ctx context.Context, env Env) (string, error) {
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if token := env.Getenv(name); token != "" {
			return token, nil
		}
	}
	output, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	if err != nil {
		return "", errors.New("no token: set GITHUB_TOKEN, or sign in with `gh auth login`")
	}
	return strings.TrimSpace(string(output)), nil
}

func repositoryName(ctx context.Context, env Env) (string, error) {
	if repository := env.Getenv("GITHUB_REPOSITORY"); repository != "" {
		return repository, nil
	}
	cmd := exec.CommandContext(ctx, "gh", "repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner")
	cmd.Dir = env.Dir
	output, err := cmd.Output()
	if err != nil {
		return "", errors.New("no repository: set GITHUB_REPOSITORY, or run inside a checkout `gh` knows")
	}
	return strings.TrimSpace(string(output)), nil
}
