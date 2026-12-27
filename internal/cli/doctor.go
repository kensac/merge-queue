package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
	"github.com/kensac/merge-queue/v2/internal/setupcheck"
)

const doctorUsage = `usage: merge-queue doctor [flags]

Checks everything the queue needs, from the root of a checkout of the
repository it merges for: the configuration, the workflow that runs it, and
on GitHub the base branch, its required checks, the workflow on the default
branch, the Actions settings and the token that opens batch pull requests.
Each thing wrong is printed with why it matters and how to fix it. The exit
status is 1 when a problem is found; a warning is something the queue works
without.

flags:
`

// level is how much a finding matters.
type level string

const (
	// fine is something checked and in place.
	fine level = "ok"
	// note is something doctor could not check.
	note level = "note"
	// warning is something the queue works without, less well.
	warning level = "warning"
	// problem is something the queue does not work without.
	problem level = "problem"
)

// finding is one thing doctor checked.
type finding struct {
	level level
	what  string
	// why it matters and how to fix it; neither is given for what is fine.
	why, fix string
}

func (f finding) print(w io.Writer) {
	// Wide enough for the longest level.
	fmt.Fprintf(w, "%-8s %s\n", f.level, f.what)
	if f.why != "" {
		fmt.Fprintf(w, "         why: %s\n", f.why)
	}
	if f.fix != "" {
		fmt.Fprintf(w, "         fix: %s\n", f.fix)
	}
}

func doctor(ctx context.Context, args []string, env Env) int {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	configPath := flags.String("config", config.DefaultPath, "the configuration, relative to the checkout")
	asked, err := parseFlags(flags, doctorUsage, args, env)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintf(env.Stderr, "Error: %v\n", err)
		}
		return 2
	}
	if asked {
		return 0
	}
	// The findings are the output; what the adapters log as they read is not.
	slog.SetDefault(slog.New(slog.NewTextHandler(env.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	findings := examine(ctx, *configPath, env)
	counts := map[level]int{}
	for _, each := range findings {
		each.print(env.Stdout)
		counts[each.level]++
	}
	fmt.Fprintln(env.Stdout)
	switch {
	case counts[problem] > 0:
		fmt.Fprintf(env.Stdout, "%d %s to fix, %d %s.\n", counts[problem], plural(counts[problem], "problem", "problems"),
			counts[warning], plural(counts[warning], "warning", "warnings"))
		return 1
	case counts[note] > 0:
		// What was not checked is not in place for all doctor knows.
		fmt.Fprintf(env.Stdout, "No problem found. %d %s, and %d %s could not be checked (see each note).\n",
			counts[warning], plural(counts[warning], "warning", "warnings"),
			counts[note], plural(counts[note], "thing", "things"))
	case counts[warning] > 0:
		fmt.Fprintf(env.Stdout, "The queue can run. %d %s.\n", counts[warning], plural(counts[warning], "warning", "warnings"))
	default:
		fmt.Fprintln(env.Stdout, "Everything the queue needs is in place.")
	}
	return 0
}

// examine is every check: the checkout's, then GitHub's.
func examine(ctx context.Context, configPath string, env Env) []finding {
	path := configPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(env.Dir, path)
	}
	c, err := config.Load(path)
	if err != nil {
		fix := "correct " + configPath + " (docs/configuration.md has every key)"
		if !exists(path) {
			fix = "write one for this repository with `merge-queue init`"
		}
		return []finding{{problem, fmt.Sprintf("%s: %v", configPath, err),
			"the queue reads what to land on, and which workflows judge a batch, from its configuration", fix}}
	}
	findings := []finding{{level: fine, what: configPath + " loads"}}
	local, workflows := examineCheckout(&c, env)
	findings = append(findings, local...)
	client, err := connect(ctx, env)
	if err != nil {
		return append(findings, finding{note, "GitHub was not asked: " + err.Error(),
			"the base branch, its required checks and the repository's settings are checked on GitHub", ""})
	}
	return append(findings, examineGitHub(ctx, client, &c, workflows, env)...)
}

// examineCheckout checks the files of the checkout, and returns the workflow
// files that run the queue.
func examineCheckout(c *config.Config, env Env) ([]finding, []string) {
	var workflows []string
	if calling := calling(env); calling != "" {
		workflows = []string{filepath.Base(calling)}
	} else if found, err := setupcheck.ReconcileWorkflows(env.Dir); err != nil {
		return []finding{{level: problem, what: err.Error()}}, nil
	} else {
		workflows = found
	}
	var findings []finding
	wiring := setupcheck.Problems(env.Dir, c, "")
	for _, each := range wiring {
		findings = append(findings, finding{level: problem, what: each})
	}
	if len(workflows) == 0 {
		return append(findings, finding{problem,
			fmt.Sprintf("no workflow in %s runs the queue (a step using %s)", setupcheck.Workflows, setupcheck.Action),
			"the queue runs as an action in this repository's own workflow, on its events and on a schedule",
			"write one for this repository with `merge-queue init`"}), nil
	}
	for _, workflow := range workflows {
		// The wiring's problems come first, and were reported once already.
		all := setupcheck.Problems(env.Dir, c, filepath.Join(env.Dir, setupcheck.Workflows, workflow))
		for _, each := range all[min(len(wiring), len(all)):] {
			findings = append(findings, finding{level: problem, what: each})
		}
		if len(all) == 0 {
			findings = append(findings, finding{level: fine,
				what: fmt.Sprintf("%s/%s agrees with the configuration", setupcheck.Workflows, workflow)})
		}
		findings = append(findings, examineCompletions(c, workflow, env)...)
	}
	return findings, workflows
}

// examineCompletions checks that the queue's workflow runs when each check
// workflow completes, which is what lands a batch without waiting.
func examineCompletions(c *config.Config, workflow string, env Env) []finding {
	text, err := os.ReadFile(filepath.Join(env.Dir, setupcheck.Workflows, workflow))
	if err != nil {
		return nil
	}
	triggering, listed := setupcheck.CompletionsOf(string(text))
	if !listed {
		return nil
	}
	var findings []finding
	for _, file := range c.CheckWorkflows {
		name, err := setupcheck.WorkflowName(env.Dir, file)
		if err != nil || slices.Contains(triggering, name) {
			continue
		}
		findings = append(findings, finding{warning,
			fmt.Sprintf("%s/%s does not run when %s (%s, in [checks] workflows) completes",
				setupcheck.Workflows, workflow, name, file),
			"a batch lands when its checks finish, and a queued pull request is ready when its own do; without " +
				"this trigger each waits for the next scheduled run",
			fmt.Sprintf("name %q under `workflow_run: workflows:` in %s/%s, and where its reconcile job's `if:` "+
				"compares github.event.workflow_run.name", name, setupcheck.Workflows, workflow)})
	}
	return findings
}

// examineGitHub checks what only GitHub knows.
func examineGitHub(ctx context.Context, client *githubapi.Client, c *config.Config, workflows []string, env Env) []finding {
	facts, err := readFacts(ctx, client)
	if err != nil {
		return []finding{{problem, err.Error(), "the queue reads and writes this repository with the same access",
			"check the repository's name and what the token may read (`gh auth status`)"}}
	}
	pages := server(env) + "/" + client.Repository
	findings := []finding{examineBase(ctx, client, c, facts)}
	findings = append(findings, examineRequirements(ctx, client, c, pages))
	for _, workflow := range workflows {
		findings = append(findings, examineDefaultBranch(ctx, client, facts, workflow))
	}
	findings = append(findings, examineActions(ctx, client, pages))
	for _, workflow := range workflows {
		text, err := os.ReadFile(filepath.Join(env.Dir, setupcheck.Workflows, workflow))
		if err != nil {
			continue
		}
		if !facts.Private {
			findings = append(findings, examinePolicy(ctx, client, workflow, string(text), pages)...)
		}
		findings = append(findings, examineSecret(ctx, client, string(text), server(env))...)
	}
	return findings
}

func examineBase(ctx context.Context, client *githubapi.Client, c *config.Config, facts repositoryFacts) finding {
	err := client.Get(ctx, client.Repo("/branches/"+githubapi.Quote(string(c.Base))), nil)
	switch {
	case err == nil:
		return finding{level: fine, what: fmt.Sprintf("the base branch %s exists", c.Base)}
	case githubapi.StatusOf(err) == http.StatusNotFound:
		return finding{problem, fmt.Sprintf("[queue] base is %q, and %s has no such branch", c.Base, client.Repository),
			"the queue builds every batch on the base and fast-forwards it",
			fmt.Sprintf("set [queue] base = %q, the default branch, or the branch you mean", facts.DefaultBranch)}
	}
	return finding{level: note, what: fmt.Sprintf("the base branch %s could not be read: %v", c.Base, err)}
}

func examineRequirements(ctx context.Context, client *githubapi.Client, c *config.Config, pages string) finding {
	repository := &githubapi.Repository{Client: client, Settings: githubapi.RepositorySettings{
		Base: c.Base, RequirementSources: c.RequirementSources, FallbackRequirements: c.FallbackRequirements,
	}}
	requirements, err := repository.CheckRequirements(ctx)
	switch {
	case err == nil:
		names := make([]string, len(requirements))
		for i, name := range domain.RequirementNames(requirements) {
			names[i] = string(name)
		}
		return finding{level: fine, what: fmt.Sprintf("a batch lands on %s when these checks pass: %s",
			c.Base, strings.Join(names, ", "))}
	case errors.Is(err, domain.ErrNoRequirementsFound):
		return finding{problem, fmt.Sprintf("no required check was found for %s", c.Base),
			"a batch lands when its required checks pass; the queue reads them from branch protection and " +
				"rulesets, and found none, or this token cannot read them",
			fmt.Sprintf("require status checks on %s with a ruleset at %s/settings/rules, or, where the plan "+
				"protects no branch, list them in the configuration: [checks] required = [\"test\"]", c.Base, pages)}
	}
	return finding{level: note, what: fmt.Sprintf("the required checks of %s could not be read: %v", c.Base, err)}
}

func examineDefaultBranch(ctx context.Context, client *githubapi.Client, facts repositoryFacts, workflow string) finding {
	name := setupcheck.Workflows + "/" + workflow
	err := client.Get(ctx, client.Repo("/contents/"+name+"?ref="+url.QueryEscape(facts.DefaultBranch)), nil)
	switch {
	case err == nil:
		return finding{level: fine, what: fmt.Sprintf("%s is on %s", name, facts.DefaultBranch)}
	case githubapi.StatusOf(err) == http.StatusNotFound:
		return finding{problem, fmt.Sprintf("%s is not on %s yet", name, facts.DefaultBranch),
			"GitHub runs a workflow on a schedule, on pull_request_target and on comments only from the default " +
				"branch, so until it is there the queue does not run",
			fmt.Sprintf("commit it with the configuration and merge them into %s yourself: the queue cannot land a "+
				"change to %s", facts.DefaultBranch, setupcheck.Workflows)}
	}
	return finding{level: note, what: fmt.Sprintf("%s could not be read on %s: %v", name, facts.DefaultBranch, err)}
}

// unreadable is how GitHub answers a token that may not read a setting.
func unreadable(err error) bool {
	status := githubapi.StatusOf(err)
	return status == http.StatusForbidden || status == http.StatusNotFound
}

func examineActions(ctx context.Context, client *githubapi.Client, pages string) finding {
	var permissions struct {
		Enabled        bool   `json:"enabled"`
		AllowedActions string `json:"allowed_actions"`
	}
	settings := pages + "/settings/actions"
	switch err := client.Get(ctx, client.Repo("/actions/permissions"), &permissions); {
	case unreadable(err):
		return finding{note, "the Actions settings could not be read with this token (it takes admin access)",
			"", "check at " + settings + " that Actions is on and may run " + setupcheck.Action}
	case err != nil:
		return finding{level: note, what: fmt.Sprintf("the Actions settings could not be read: %v", err)}
	case !permissions.Enabled:
		return finding{problem, "Actions is off for this repository", "the queue runs as a workflow",
			"allow actions at " + settings}
	case permissions.AllowedActions == "local_only":
		return finding{problem, "Actions may only run actions of this repository's owner",
			"the queue's workflow uses " + setupcheck.Action + " and actions/checkout",
			"allow them at " + settings}
	case permissions.AllowedActions == "selected":
		return finding{warning, "Actions may only run selected actions",
			"the queue's workflow uses " + setupcheck.Action + " and actions/checkout; if either is not selected, " +
				"its runs fail before they start",
			"check that both are allowed at " + settings}
	}
	return finding{level: fine, what: "Actions is on and may run " + setupcheck.Action}
}

// restrictsEvents is the type of the policy rule that allows events.
const restrictsEvents = "restrict_action_events"

type policy struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Enforcement string `json:"enforcement"`
	Conditions  struct {
		WorkflowPath struct {
			Include []string `json:"include"`
			Exclude []string `json:"exclude"`
		} `json:"workflow_path"`
	} `json:"conditions"`
	Rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			AllowedEvents []string `json:"allowed_events"`
		} `json:"parameters"`
	} `json:"rules"`
}

// appliesTo reports whether an active policy covers a workflow's path.
func (p policy) appliesTo(workflowPath string) bool {
	if p.Enforcement != "active" {
		return false
	}
	names := func(pattern string) bool {
		matched, err := path.Match(pattern, workflowPath)
		return pattern == workflowPath || (err == nil && matched)
	}
	paths := p.Conditions.WorkflowPath
	return (len(paths.Include) == 0 || slices.ContainsFunc(paths.Include, names)) &&
		!slices.ContainsFunc(paths.Exclude, names)
}

// examinePolicy checks, on a public repository, that an Actions policy lets
// the queue's workflow run on pull_request_target and its other events.
func examinePolicy(ctx context.Context, client *githubapi.Client, workflow, text, pages string) []finding {
	uses := setupcheck.Triggers(text)
	const target = "pull_request_target"
	if !slices.Contains(uses, target) {
		return nil
	}
	name := setupcheck.Workflows + "/" + workflow
	const why = "GitHub blocks pull_request_target on a public repository unless an Actions policy allows it: the " +
		"runs end in startup_failure, and a labelled pull request waits for the next scheduled run"
	var listed struct {
		Policies []policy `json:"policies"`
	}
	if err := client.Get(ctx, client.Repo("/actions/policies"), &listed); err != nil {
		return []finding{{note, fmt.Sprintf("the Actions policies could not be read, so whether %s may run on "+
			"%s is unknown", name, target), why, "if its runs end in startup_failure, allow the event under " +
			pages + "/settings/actions (Policies)"}}
	}
	var allowed []string
	for _, each := range listed.Policies {
		var whole policy
		err := client.Get(ctx, client.Repo(fmt.Sprintf("/actions/policies/%d", each.ID)), &whole)
		if err != nil || !whole.appliesTo(name) {
			continue
		}
		for _, rule := range whole.Rules {
			if rule.Type == restrictsEvents {
				allowed = append(allowed, rule.Parameters.AllowedEvents...)
			}
		}
	}
	if !slices.Contains(allowed, target) {
		body, _ := json.Marshal(map[string]any{
			"name": "Allow " + target + " for the merge queue", "enforcement": "active",
			"conditions": map[string]any{"workflow_path": map[string]any{"include": []string{name}, "exclude": []string{}}},
			"rules": []any{map[string]any{"type": restrictsEvents,
				"parameters": map[string]any{"allowed_events": uses}}},
		})
		return []finding{{warning, fmt.Sprintf("no Actions policy allows %s to run on %s", name, target), why,
			fmt.Sprintf("allow it for this workflow only, under %s/settings/actions (Policies) or with:\n"+
				"           echo '%s' | gh api -X POST repos/%s/actions/policies --input -",
				pages, body, client.Repository)}}
	}
	var missing []string
	for _, event := range uses {
		if !slices.Contains(allowed, event) {
			missing = append(missing, event)
		}
	}
	if len(missing) > 0 {
		return []finding{{warning, fmt.Sprintf("the Actions policy for %s does not allow %s, which it triggers on",
			name, strings.Join(missing, ", ")),
			"the policy's allowed_events is an allowlist: the workflow never runs on an event it leaves out " +
				"(without issues, the dashboard's boxes do nothing)",
			"add them to the policy under " + pages + "/settings/actions (Policies)"}}
	}
	return []finding{{level: fine, what: fmt.Sprintf("an Actions policy allows %s its events, %s among them", name, target)}}
}

var (
	// tokenInput finds what a workflow passes as the action's
	// pull-request-token.
	tokenInput = regexp.MustCompile(`(?m)^[ \t]*pull-request-token[ \t]*:[ \t]*([^\s#].*)$`)
	// tokenSecret is that input when it is one secret.
	tokenSecret = regexp.MustCompile(`^["']?\$\{\{\s*secrets\.([A-Za-z0-9_]+)\s*\}\}`)
)

// examineSecret checks that the secret holding the token that opens batch
// pull requests exists.
func examineSecret(ctx context.Context, client *githubapi.Client, text, server string) []finding {
	const why = "a pull request the workflow token opens starts no CI, so the queue opens each batch's pull request " +
		"with this token; without it the run log names each batch that needs one, for someone to open"
	create := fmt.Sprintf("create a fine-grained token for %s with \"Pull requests: Read and write\" and nothing "+
		"else at %s/settings/personal-access-tokens/new, then `gh secret set %%s --repo %s`",
		client.Repository, server, client.Repository)
	input := tokenInput.FindStringSubmatch(text)
	if input == nil {
		return []finding{{warning, "the workflow passes the action no pull-request-token", why,
			fmt.Sprintf(create, pullRequestTokenSecret) + ", and pass it to the action's reconcile step: " +
				"`pull-request-token: ${{ secrets." + pullRequestTokenSecret + " }}`"}}
	}
	match := tokenSecret.FindStringSubmatch(input[1])
	if match == nil {
		// Such as a GitHub App's token, made by a step before.
		return []finding{{level: fine, what: "the workflow passes the action a pull-request-token"}}
	}
	secret := match[1]
	switch err := client.Get(ctx, client.Repo("/actions/secrets/"+githubapi.Quote(secret)), nil); {
	case err == nil:
		return []finding{{level: fine, what: fmt.Sprintf("the secret %s, which opens batch pull requests, is set", secret)}}
	case githubapi.StatusOf(err) == http.StatusNotFound:
		if organizationSecret(ctx, client, secret) {
			return []finding{{level: fine, what: fmt.Sprintf(
				"the organisation's secret %s, which opens batch pull requests, is shared with this repository", secret)}}
		}
		return []finding{{warning, fmt.Sprintf("the secret %s is not set", secret), why, fmt.Sprintf(create, secret)}}
	default:
		return []finding{{level: note, what: fmt.Sprintf("the secret %s could not be read with this token "+
			"(`gh secret list` shows whether it is set)", secret)}}
	}
}

// organizationSecret reports whether the repository's organisation shares a
// secret with it. A repository of a user account has none, and GitHub
// answers the question with an error.
func organizationSecret(ctx context.Context, client *githubapi.Client, name string) bool {
	found := false
	err := githubapi.Paginate(ctx, client, client.Repo("/actions/organization-secrets"), "secrets",
		func(secret struct {
			Name string `json:"name"`
		},
		) error {
			found = found || strings.EqualFold(secret.Name, name)
			return nil
		})
	return err == nil && found
}
