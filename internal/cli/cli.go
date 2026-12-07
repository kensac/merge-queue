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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kensac/merge-queue/internal/config"
	"github.com/kensac/merge-queue/internal/github"
	"github.com/kensac/merge-queue/internal/gitops"
	"github.com/kensac/merge-queue/internal/runner"
	"github.com/kensac/merge-queue/internal/setup"
	"github.com/kensac/merge-queue/internal/store"
)

// Env is what the command line reads from its process; tests replace it.
type Env struct {
	Getenv  func(string) string
	Stdout  io.Writer
	Stderr  io.Writer
	Version string
	// Dir is the working directory; "" is the process's.
	Dir   string
	Clock runner.Clock
}

const usage = `usage: merge-queue <action> [flags]

actions:
  run          one reconcile run
  event        reconcile for an Actions event
  command      apply the /queue command in an issue_comment event
  check-setup  check the calling repository's wiring
  version      print the version

flags:
`

type options struct {
	action         string
	dryRun         bool
	config         string
	assumeLabelled string
	watchMinutes   float64
}

func parse(args []string, stderr io.Writer) (options, error) {
	flags := flag.NewFlagSet("merge-queue", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o options
	flags.BoolVar(&o.dryRun, "dry-run", false, "log every write instead of making it")
	flags.StringVar(&o.config, "config", config.DefaultPath, "the configuration, relative to the checkout")
	flags.StringVar(&o.assumeLabelled, "assume-labelled", "",
		"with --dry-run: plan as if these pull requests (N,N) carried the queue label")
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
		return o, err
	}
	if flags.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	if o.assumeLabelled != "" && !o.dryRun {
		return o, errors.New("--assume-labelled only makes sense with --dry-run")
	}
	if o.watchMinutes < 0 {
		return o, errors.New("--watch-minutes must not be negative")
	}
	return o, nil
}

// Main runs the command line and returns the exit code.
func Main(ctx context.Context, args []string, env Env) int {
	slog.SetDefault(slog.New(slog.NewTextHandler(env.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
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
		env.Clock = runner.RealClock{}
	}
	switch o.action {
	case "version":
		fmt.Fprintln(env.Stdout, env.Version)
		return 0
	case "check-setup":
		return checkSetup(o, env)
	}
	run, err := buildContext(ctx, o, env)
	if err != nil {
		fmt.Fprintf(env.Stderr, "Error: %v\n", err)
		return 1
	}
	eventName := env.Getenv("GITHUB_EVENT_NAME")
	if o.action == "command" {
		return command(ctx, run, env, eventName)
	}
	if o.action == "event" && eventName == "issue_comment" {
		slog.Warn("comment commands are applied by `command` in a job outside the queue's " +
			"concurrency group; this run only reconciles")
	}
	return reconcile(ctx, o, env, run)
}

func reconcile(ctx context.Context, o options, env Env, run *runner.Context) int {
	summary, closeSummary := summaryWriter(env)
	defer closeSummary()
	failed := runner.RunOnce(ctx, run, env.Stdout, summary)
	if o.watchMinutes == 0 || o.dryRun {
		return code(failed)
	}
	deadline := env.Clock.Now().Add(time.Duration(o.watchMinutes * float64(time.Minute)))
	for {
		inFlight, err := runner.InFlight(ctx, run)
		if err != nil {
			slog.Error("reading the state", "error", err)
			return 1
		}
		if !inFlight || !env.Clock.Now().Before(deadline) {
			break
		}
		if err := runner.WaitForFirstBatch(ctx, run, env.Clock, deadline); err != nil {
			slog.Error("watching the batch", "error", err)
			return 1
		}
		if run, err = buildContext(ctx, o, env); err != nil {
			slog.Error("starting the next reconcile", "error", err)
			return 1
		}
		failed = runner.RunOnce(ctx, run, env.Stdout, summary) || failed
	}
	inFlight, err := runner.InFlight(ctx, run)
	if err != nil {
		slog.Error("reading the state", "error", err)
		return 1
	}
	if inFlight && run.Repo.MayLand {
		// Hand the watch to a fresh run before this job's timeout, so the
		// queue never depends on the schedule firing.
		if err := runner.Dispatch(ctx, run, workflowName(env)); err != nil {
			slog.Error("handing over to the next run", "error", err)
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

func command(ctx context.Context, run *runner.Context, env Env, eventName string) int {
	if eventName != "issue_comment" {
		slog.Error("command handles issue_comment events", "event", eventName)
		return 1
	}
	data, err := os.ReadFile(env.Getenv("GITHUB_EVENT_PATH"))
	if err != nil {
		slog.Error("reading the event", "error", err)
		return 1
	}
	var event runner.CommentEvent
	if err := json.Unmarshal(data, &event); err != nil {
		slog.Error("reading the event", "error", err)
		return 1
	}
	if err := runner.HandleCommand(ctx, run, event, workflowName(env)); err != nil {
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
	return setup.CallingWorkflowFrom(env.Dir, env.Getenv("GITHUB_WORKFLOW_REF"))
}

func checkSetup(o options, env Env) int {
	path := o.config
	if !filepath.IsAbs(path) {
		path = filepath.Join(env.Dir, path)
	}
	c, err := config.Load(path)
	if err != nil {
		fmt.Fprintf(env.Stdout, "Error: %s: %v\n", o.config, err)
		return 1
	}
	found := setup.Problems(env.Dir, &c, calling(env))
	for _, line := range found {
		fmt.Fprintf(env.Stdout, "Error: %s\n", line)
	}
	return code(len(found) > 0)
}

func buildContext(ctx context.Context, o options, env Env) (*runner.Context, error) {
	path := o.config
	if !filepath.IsAbs(path) {
		path = filepath.Join(env.Dir, path)
	}
	c, err := config.Load(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", o.config, err)
	}
	repository, err := repositoryName(ctx, env)
	if err != nil {
		return nil, err
	}
	token, err := tokenOf(ctx, env)
	if err != nil {
		return nil, err
	}
	apiURL := env.Getenv("GITHUB_API_URL")
	api := github.New(token, repository, apiURL)
	onActions := env.Getenv("GITHUB_ACTIONS") == "true"
	// MERGE_QUEUE_TOKEN opens batch pull requests and nothing else: its
	// events start workflows, which the workflow token's do not. It has no
	// write access to contents, so it can never push to the base. On Actions
	// every push and every landing is the workflow token's. Off Actions the
	// token is a person's, which opens pull requests and pushes, and never
	// lands.
	prToken := env.Getenv("MERGE_QUEUE_TOKEN")
	prAPI := api
	if prToken != "" {
		prAPI = github.New(prToken, repository, apiURL)
	}
	repo := runner.NewRepo(api, prAPI, &c, o.dryRun)
	repo.CanOpenPullRequests = prToken != "" || !onActions
	repo.MayLand = onActions
	repo.AssumeLabelled = map[int]bool{}
	for part := range strings.SplitSeq(o.assumeLabelled, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		number, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("--assume-labelled: %q is not a pull request number", part)
		}
		repo.AssumeLabelled[number] = true
	}
	return &runner.Context{
		Config:                 &c,
		Repo:                   repo,
		Store:                  &store.Branch{API: api, Branch: c.StateBranch, Path: c.StatePath},
		Git:                    gitops.New(ctx, env.Dir),
		CanPushWorkflows:       !onActions,
		PushesTriggerWorkflows: !onActions,
		Now:                    env.Clock.Now,
	}, nil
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
