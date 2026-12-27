package setupcheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kensac/merge-queue/v2/examples"
	"github.com/kensac/merge-queue/v2/internal/config"
)

// This file writes a repository's setup: the configuration and the calling
// workflow, each the documented example with this repository's names in
// place of the example's. Nothing here is a second copy of an example, so
// what `init` writes cannot drift from what the documentation shows.

// Action is the repository the queue's action is used from.
const Action = "kensac/merge-queue"

// QueueWorkflow is the file, in Workflows, the calling workflow is written to.
const QueueWorkflow = "merge-queue.yml"

// What the examples name, replaced by a repository's own.
const (
	// exampleCheckWorkflow is the name (`name:`) of the workflow the example
	// takes to produce the required checks.
	exampleCheckWorkflow = "CI"
	exampleTrigger       = "workflows: [" + exampleCheckWorkflow + "]"
	exampleFilter        = "github.event.workflow_run.name == '" + exampleCheckWorkflow + "'"
	// exampleSchedule reconciles every five minutes, the shortest interval
	// GitHub schedules; hourlySchedule is what the example's own comment tells
	// a private repository to use, where every run is billed.
	exampleSchedule = "- cron: '*/5 * * * *'"
	hourlySchedule  = "- cron: '0 * * * *'"
)

// examplePin is each `uses:` line of the example: the action at a commit,
// with the release in a comment.
var examplePin = regexp.MustCompile(regexp.QuoteMeta(Action) + `@\S+ # \S+`)

// Pin is the release of the action a workflow runs.
type Pin struct {
	// Ref is what `uses:` names: the release's commit, or its tag when the
	// commit is not known.
	Ref string
	// Version is the release, written in a comment beside Ref.
	Version string
}

// usesAction matches a step running the queue's action.
var usesAction = regexp.MustCompile(`(?m)^\s*(?:-\s*)?uses\s*:\s*["']?` + regexp.QuoteMeta(Action) + `@`)

// pullRequestEvent is the event a workflow that produces a pull request's
// required checks runs on.
const pullRequestEvent = "pull_request"

// workflowFiles lists the workflow files of a checkout, sorted.
func workflowFiles(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, Workflows))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing %s: %w", Workflows, err)
	}
	var files []string
	for _, entry := range entries {
		if name := entry.Name(); !entry.IsDir() && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
			files = append(files, name)
		}
	}
	slices.Sort(files)
	return files, nil
}

// PullRequestWorkflows lists the workflow files of a checkout that run on
// pull requests and do not run the queue: the candidates for [checks]
// workflows.
func PullRequestWorkflows(root string) ([]string, error) {
	return workflowsWhere(root, func(text string) bool {
		return slices.Contains(Triggers(text), pullRequestEvent) && !usesAction.MatchString(text)
	})
}

// ReconcileWorkflows lists the workflow files of a checkout that run the
// queue's action to reconcile: in at least one step that is not in command
// mode.
func ReconcileWorkflows(root string) ([]string, error) {
	return workflowsWhere(root, func(text string) bool {
		return len(usesAction.FindAllString(text, -1)) > len(commandMode.FindAllString(text, -1))
	})
}

func workflowsWhere(root string, matches func(text string) bool) ([]string, error) {
	files, err := workflowFiles(root)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, file := range files {
		text, err := os.ReadFile(filepath.Join(root, Workflows, file))
		if err != nil {
			return nil, fmt.Errorf("reading %s/%s: %w", Workflows, file, err)
		}
		if matches(string(text)) {
			found = append(found, file)
		}
	}
	return found, nil
}

var (
	eventName = regexp.MustCompile(`[a-z_]+`)
	// eventEntry is an event under a block `on:`, as a key or a list item.
	eventEntry = regexp.MustCompile(`^(?:-\s*)?["']?([a-z_]+)["']?\s*(?::.*|#.*)?$`)
)

// Triggers lists the events a workflow's text triggers on: what its `on:`
// names, in its inline value (`on: push`, `on: [push, schedule]`) or as the
// entries of its block at the block's own indent. A key of the same name
// anywhere else, such as `issues: write` under permissions, is not one.
func Triggers(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i, line := range lines {
		match := onKey.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if inline := strings.TrimSpace(match[1]); inline != "" && !strings.HasPrefix(inline, "#") {
			return eventName.FindAllString(yamlComment.ReplaceAllString(inline, ""), -1)
		}
		var events []string
		indent := 0
		for _, entry := range lines[i+1:] {
			trimmed := strings.TrimSpace(entry)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			depth := len(entry) - len(strings.TrimLeft(entry, " "))
			if depth == 0 {
				break
			}
			if indent == 0 {
				indent = depth
			}
			if entry := eventEntry.FindStringSubmatch(trimmed); depth == indent && entry != nil {
				events = append(events, entry[1])
			}
		}
		return events
	}
	return nil
}

// completions matches the workflows a workflow_run trigger names, written
// as a flow sequence on one line, as the example writes them.
var completions = regexp.MustCompile(`(?m)^\s+workflows\s*:\s*\[(.*)\]\s*(?:#.*)?$`)

// CompletionsOf lists the workflows whose completion a workflow's text
// triggers on, by name. listed is false when it names none in a form this
// reads (a flow sequence on one line), so nothing can be said of them.
func CompletionsOf(text string) (names []string, listed bool) {
	match := completions.FindStringSubmatch(text)
	if match == nil {
		return nil, false
	}
	// A name may hold a comma inside its quotes; a quote doubled inside
	// single quotes closes and opens them again.
	var name strings.Builder
	var quote rune
	quoted := false
	flush := func() {
		if trimmed := strings.TrimSpace(name.String()); trimmed != "" {
			names = append(names, unquoteYAML(trimmed))
		}
		name.Reset()
		quote, quoted = 0, false
	}
	for _, r := range match[1] {
		switch {
		case !quoted && r == ',':
			flush()
			continue
		case strings.TrimSpace(name.String()) == "" && (r == '\'' || r == '"'):
			quote, quoted = r, true
		case quote != 0 && r == quote:
			quoted = !quoted
		}
		name.WriteRune(r)
	}
	flush()
	return names, true
}

// unquoteYAML reads a YAML scalar on one line: single-quoted, double-quoted
// or plain.
func unquoteYAML(scalar string) string {
	switch {
	case len(scalar) >= 2 && scalar[0] == '\'' && scalar[len(scalar)-1] == '\'':
		return strings.ReplaceAll(scalar[1:len(scalar)-1], "''", "'")
	case len(scalar) >= 2 && scalar[0] == '"' && scalar[len(scalar)-1] == '"':
		if unquoted, err := strconv.Unquote(scalar); err == nil {
			return unquoted
		}
		return scalar[1 : len(scalar)-1]
	}
	return scalar
}

var (
	topLevelName = regexp.MustCompile(`(?m)^name\s*:[ \t]*(\S.*?)[ \t\r]*$`)
	yamlComment  = regexp.MustCompile(`\s+#.*$`)
)

// WorkflowName is the name GitHub knows a workflow file by, which a
// workflow_run trigger and its event name it by: its top-level `name:`, or
// its path in the repository when it has none.
func WorkflowName(root, file string) (string, error) {
	text, err := os.ReadFile(filepath.Join(root, Workflows, file))
	if err != nil {
		return "", fmt.Errorf("reading %s/%s: %w", Workflows, file, err)
	}
	match := topLevelName.FindSubmatch(text)
	if match == nil {
		return Workflows + "/" + file, nil
	}
	name := string(match[1])
	if unquoted := unquoteYAML(name); unquoted != name {
		return unquoted, nil
	}
	// What follows the name is a comment, unless it was inside its quotes.
	if name = yamlComment.ReplaceAllString(name, ""); name == "" || strings.HasPrefix(name, "#") {
		return Workflows + "/" + file, nil
	}
	return unquoteYAML(name), nil
}

// Configuration is the example configuration for a repository whose base
// branch is base and whose required checks come from the workflow files
// named.
func Configuration(base string, workflows []string) string {
	return ConfigurationFrom(examples.Configuration, base, workflows)
}

// ConfigurationFrom is a configuration's text with its base and its check
// workflows set, and every other line as it was.
func ConfigurationFrom(text, base string, workflows []string) string {
	quoted := make([]string, len(workflows))
	for i, workflow := range workflows {
		quoted[i] = tomlString(workflow)
	}
	text = setKey(text, "queue", "base", tomlString(base))
	return setKey(text, "checks", "workflows", "["+strings.Join(quoted, ", ")+"]")
}

// tomlString writes a TOML basic string.
func tomlString(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

var tableHeader = regexp.MustCompile(`^\[([^\]]+)\]\s*(?:#.*)?$`)

// setKey sets a key of a table in a TOML text, keeping every other line as
// it is: the key's own line is rewritten, or the key is added under the
// table's header, or the table is added at the end.
func setKey(text, table, key, value string) string {
	assignment := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `\s*=`)
	line := key + " = " + value
	lines := strings.Split(text, "\n")
	header := -1
	for i, each := range lines {
		if match := tableHeader.FindStringSubmatch(each); match != nil {
			if header >= 0 {
				break
			}
			if match[1] == table {
				header = i
			}
			continue
		}
		if header >= 0 && assignment.MatchString(each) {
			lines[i] = line
			return strings.Join(lines, "\n")
		}
	}
	if header < 0 {
		return strings.TrimRight(text, "\n") + "\n\n[" + table + "]\n" + line + "\n"
	}
	return strings.Join(slices.Insert(lines, header+1, line), "\n")
}

// Workflow is the example calling workflow for a configuration: triggered
// by, and filtering on, the check workflows' names (as GitHub knows them, see
// WorkflowName), the configuration's labels and its batch prefix, running
// the action at pin, and scheduled hourly rather than every five minutes
// when hourly is set.
//
// It fails when the example no longer says something this replaces, so a
// change to the example that this does not follow is found by the tests and
// never written into a repository.
func Workflow(c *config.Config, checkWorkflows []string, hourly bool, pin Pin) (string, error) {
	if len(checkWorkflows) == 0 {
		return "", fmt.Errorf("no workflow to trigger on: name the workflows that produce the required checks")
	}
	listed := make([]string, len(checkWorkflows))
	for i, name := range checkWorkflows {
		listed[i] = yamlScalar(name)
	}
	filter := "github.event.workflow_run.name == " + expressionString(checkWorkflows[0])
	if len(checkWorkflows) > 1 {
		names, err := json.Marshal(checkWorkflows)
		if err != nil {
			return "", fmt.Errorf("writing the workflows' names: %w", err)
		}
		filter = "contains(fromJSON(" + expressionString(string(names)) + "), github.event.workflow_run.name)"
	}
	schedule := exampleSchedule
	if hourly {
		schedule = hourlySchedule
	}
	example := config.Default()
	replacements := []string{
		exampleTrigger, "workflows: [" + strings.Join(listed, ", ") + "]",
		exampleFilter, filter,
		exampleSchedule, schedule,
		expressionString(string(example.QueueLabel)), expressionString(string(c.QueueLabel)),
		expressionString(string(example.HotfixLabel)), expressionString(string(c.HotfixLabel)),
		expressionString(example.BatchBranchPrefix), expressionString(c.BatchBranchPrefix),
		expressionString(string(example.DashboardLabel)), expressionString(string(c.DashboardLabel)),
	}
	text := examples.Workflow
	for i := 0; i < len(replacements); i += 2 {
		if !strings.Contains(text, replacements[i]) {
			return "", fmt.Errorf("examples/%s no longer says %q, which the generated workflow replaces", QueueWorkflow, replacements[i])
		}
	}
	if !examplePin.MatchString(text) {
		return "", fmt.Errorf("examples/%s no longer pins %s by commit with its release in a comment", QueueWorkflow, Action)
	}
	// One pass, so a name that reads like another of the example's is never
	// replaced twice.
	text = strings.NewReplacer(replacements...).Replace(text)
	return examplePin.ReplaceAllLiteralString(text, Action+"@"+pin.Ref+" # "+pin.Version), nil
}

// expressionString writes a string literal of a GitHub Actions expression.
func expressionString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

// plainScalar is a name YAML reads as that string with no quoting.
var plainScalar = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

// yamlWords are plain scalars YAML 1.1 reads as a boolean or null, not a string.
var yamlWords = []string{"true", "false", "yes", "no", "on", "off", "y", "n", "null"}

// yamlScalar writes a string in a YAML flow sequence: as it is when YAML
// reads it back unchanged, single-quoted otherwise.
func yamlScalar(value string) string {
	if plainScalar.MatchString(value) && !slices.Contains(yamlWords, strings.ToLower(value)) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
