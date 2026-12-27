// Package setupcheck checks whether the repository calling the queue is wired up
// the way the queue needs.
//
// The configuration names workflows and labels that live in the calling
// repository, where nothing else checks them: a workflow renamed in [checks]
// workflows leaves every batch waiting on checks that never run, a second
// stage workflow that cannot be dispatched leaves it waiting on the second
// stage's, and a label the calling workflow does not filter on is never
// seen. The action runs this before every reconcile, so a mismatch fails the
// run that would otherwise have waited on it silently.
package setupcheck

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/config"
)

// Workflows is where a repository's workflows live.
const Workflows = ".github/workflows"

var workflowRef = regexp.MustCompile(`/(\.github/workflows/[^@]+)@`)

// CallingWorkflowFrom is the workflow file running the queue on Actions,
// from the value of GITHUB_WORKFLOW_REF
// (`owner/repo/.github/workflows/<file>@<ref>`), or "" off Actions.
func CallingWorkflowFrom(root, ref string) string {
	match := workflowRef.FindStringSubmatch(ref)
	if match == nil {
		return ""
	}
	return filepath.Join(root, match[1])
}

// A step running the action in command mode.
var commandMode = regexp.MustCompile(`(?m)^\s+mode\s*:\s*["']?command["']?\s*(?:#.*)?$`)

// The events the queue's workflows are asked about.
const (
	dispatchEvent = "workflow_dispatch"
	commentEvent  = "issue_comment"
	issuesEvent   = "issues"
	// editedType is the type of issues event a ticked box on the dashboard
	// arrives as.
	editedType = "edited"
)

// Dispatchable reports whether a workflow's text has a workflow_dispatch trigger.
func Dispatchable(text string) bool { return readOn(text).triggersOn(dispatchEvent) }

// HandlesCommands reports whether a workflow that receives comments applies
// them in command mode.
func HandlesCommands(text string) bool {
	return !readOn(text).triggersOn(commentEvent) || commandMode.MatchString(text)
}

// ActsOnDashboardEdits reports whether a workflow triggers on edits of
// issues (issues, with edited among its types if it names any) and applies
// them in command mode, as the dashboard's boxes need.
func ActsOnDashboardEdits(text string) bool {
	return commandMode.MatchString(text) && readOn(text).onIssueEdits()
}

// onBlock is what a workflow's top-level `on:` holds. The queue has no YAML
// parser and needs only the events named there and the types of one of
// them, so it reads the block by its lines: a key anywhere else in the file
// is not taken for a trigger, and a form of `on:` YAML allows is not refused.
type onBlock struct {
	// inline is the value beside `on:`: an event, or a flow list or mapping
	// of them, which may also start on the next line.
	inline string
	// lines are otherwise the lines under it, up to the next top-level key,
	// without comments and blank lines.
	lines []string
}

var (
	onKey = regexp.MustCompile(`^["']?on["']?\s*:\s*(.*)$`)
	word  = regexp.MustCompile(`[A-Za-z_]+`)
)

// readOn is the workflow's `on:` block; empty when it has none.
func readOn(text string) onBlock {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := range lines {
		lines[i] = uncommented(lines[i])
	}
	for i, line := range lines {
		match := onKey.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		var under []string
		for _, line := range lines[i+1:] {
			// A list's items may sit at the key's own indentation.
			if line != "" && indentOf(line) == 0 && !strings.HasPrefix(line, "-") {
				break
			}
			if line != "" {
				under = append(under, line)
			}
		}
		if match[1] != "" {
			return onBlock{inline: listValue(match[1], under)}
		}
		if len(under) > 0 {
			if first := strings.TrimSpace(under[0]); strings.HasPrefix(first, "[") || strings.HasPrefix(first, "{") {
				return onBlock{inline: listValue(first, under[1:])}
			}
		}
		return onBlock{lines: under}
	}
	return onBlock{}
}

// uncommented is a line without its comment and trailing space. A # starts
// a comment at the start of the line or after a space, outside quotes.
func uncommented(line string) string {
	var quote rune
	for i, char := range line {
		switch {
		case quote != 0:
			if char == quote {
				quote = 0
			}
		case char == '"' || char == '\'':
			quote = char
		case char == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t'):
			return strings.TrimRight(line[:i], " \t")
		}
	}
	return strings.TrimRight(line, " \t\r")
}

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

// listValue is a list begun in value with the lines it runs on to: a flow
// list or mapping until its brackets close, or the items of a block list.
func listValue(value string, following []string) string {
	block := value == ""
	for _, line := range following {
		item := strings.TrimSpace(line)
		open := strings.Count(value, "[")+strings.Count(value, "{") > strings.Count(value, "]")+strings.Count(value, "}")
		if runsOn := open || block && strings.HasPrefix(item, "-"); !runsOn {
			break
		}
		value += " " + item
	}
	return value
}

// outermost is a flow value without what its entries hold, so that a branch
// or an input is not taken for an event: {push: {branches: [main]}} is
// {push: }.
func outermost(flow string) string {
	var kept strings.Builder
	depth := 0
	for _, char := range flow {
		switch char {
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		}
		if depth > 1 {
			char = ' '
		}
		kept.WriteRune(char)
	}
	return kept.String()
}

// entry reads one line of a block: its key, without a list item's dash or
// quotes, and the value beside it.
func entry(line string) (key, value string) {
	key, value, _ = strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "-"), ":")
	return strings.Trim(strings.TrimSpace(key), `"'`), strings.TrimSpace(value)
}

// event is an event's entry among the block's own, at the block's first
// indentation, with the lines indented under it.
func (b onBlock) event(name string) (value string, under []string, found bool) {
	if len(b.lines) == 0 {
		return "", nil, false
	}
	indent := indentOf(b.lines[0])
	for i, line := range b.lines {
		key, value := entry(line)
		if indentOf(line) != indent || key != name {
			continue
		}
		end := i + 1
		for end < len(b.lines) && indentOf(b.lines[end]) > indent {
			end++
		}
		return value, b.lines[i+1 : end], true
	}
	return "", nil, false
}

// triggersOn reports whether the event is a trigger, in any of the forms
// `on:` takes: a mapping key, a block or flow list item, or the bare value.
func (b onBlock) triggersOn(name string) bool {
	if b.inline != "" {
		return slices.Contains(word.FindAllString(outermost(b.inline), -1), name)
	}
	_, _, found := b.event(name)
	return found
}

// onIssueEdits reports whether edits of issues are a trigger: issues, with
// edited among its types if it names any.
func (b onBlock) onIssueEdits() bool {
	if b.inline != "" {
		return b.triggersOn(issuesEvent)
	}
	value, under, found := b.event(issuesEvent)
	if !found {
		return false
	}
	names := func(types string) bool { return slices.Contains(word.FindAllString(types, -1), editedType) }
	if value != "" {
		return value == "{}" || names(listValue(value, under))
	}
	for i, line := range under {
		if key, types := entry(line); key == "types" {
			return names(listValue(types, under[i+1:]))
		}
	}
	return true
}

// Problems is what is wrong with the calling repository's setup; empty when
// nothing is. workflow is the calling workflow's path, or "".
func Problems(root string, c *config.Config, workflow string) []string {
	found := workflowProblems(root, c)
	if c.Dashboard {
		switch acting, labelled := dashboardEditsHandled(root, string(c.DashboardLabel)); {
		case !acting:
			found = append(found, "[dashboard] issue is on, and no workflow in "+Workflows+" triggers on "+
				"`issues: types: [edited]` and runs a step with `mode: command`, so ticking a box on the dashboard "+
				"would do nothing (see examples/merge-queue.yml)")
		case !labelled:
			found = append(found, fmt.Sprintf("[dashboard] issue is on, and every workflow in %s that acts on "+
				"the dashboard's edits filters them by an issue label other than '%s', its [dashboard] label, "+
				"so ticking a box on the dashboard would do nothing", Workflows, c.DashboardLabel))
		}
	}
	if workflow == "" {
		return found
	}
	data, err := os.ReadFile(workflow)
	if err != nil {
		return found
	}
	text := string(data)
	relative, err := filepath.Rel(root, workflow)
	if err != nil {
		relative = workflow
	}
	relative = filepath.ToSlash(relative)
	// A run watching a batch hands over to a fresh run by dispatching it, and
	// a command dispatches it to reconcile the label it changed.
	if !Dispatchable(text) {
		found = append(found, relative+" has no workflow_dispatch trigger, which the watch hands over through "+
			"and a /queue command starts a reconcile with: add `workflow_dispatch:` under its `on:`")
	}
	// Comment commands are applied in command mode, outside the concurrency
	// group, or a superseded run loses them.
	if !HandlesCommands(text) {
		found = append(found, relative+" triggers on issue_comment and runs no step "+
			"with `mode: command` to apply comment commands (see the command job in examples/merge-queue.yml)")
	}
	// The calling workflow filters events before a runner is spent, by these
	// names, quoted as YAML strings.
	names := []struct{ key, name string }{
		{"[queue] label", string(c.QueueLabel)},
		{"[queue] hotfix_label", string(c.HotfixLabel)},
		{"[queue] batch_branch_prefix", c.BatchBranchPrefix},
	}
	for _, each := range names {
		if !strings.Contains(text, quoted(each.name)) {
			found = append(found, fmt.Sprintf("%s does not filter events by '%s' (%s): its `if:` must name it, "+
				"quoted like that, or the events it filters by another name never start a reconcile",
				relative, each.name, each.key))
		}
	}
	return found
}

// quoted is a name as a workflow's expressions write it: a string in single
// quotes, as in contains(github.event.pull_request.labels.*.name, 'name').
func quoted(name string) string { return "'" + name + "'" }

// workflowProblems is what is wrong with the workflows the configuration
// names: one that is no file, and one the queue dispatches that cannot be
// dispatched. Each problem names the key that names the workflow, where it is
// fixed. Each file is read once, however many keys name it.
func workflowProblems(root string, c *config.Config) []string {
	named := []struct {
		key       string
		workflows []string
		// dispatched is when the queue dispatches them, or "" if it never does.
		dispatched string
	}{
		{"[checks] workflows", c.CheckWorkflows, ""},
		{"[checks] after_land_dispatch", c.AfterLandingWorkflows, "after a landing"},
		{"[checks] second_stage_workflows", c.SecondStageWorkflows, "on batch branches for the second stage"},
	}
	var found []string
	// The text of each workflow that exists.
	texts := map[string]string{}
	missing := map[string]bool{}
	for _, each := range named {
		for _, name := range each.workflows {
			if _, read := texts[name]; read || missing[name] {
				continue
			}
			// A name that is a directory fails to read, as one that is nothing.
			text, err := os.ReadFile(filepath.Join(root, Workflows, name))
			if err != nil {
				missing[name] = true
				found = append(found, fmt.Sprintf("%s/%s, named in %s, does not exist", Workflows, name, each.key))
				continue
			}
			texts[name] = string(text)
		}
	}
	for _, each := range named {
		for _, name := range each.workflows {
			if text, exists := texts[name]; each.dispatched != "" && exists && !Dispatchable(text) {
				found = append(found, fmt.Sprintf("%s/%s (%s) is dispatched %s and has no %s trigger: add `%s:` under its `on:`",
					Workflows, name, each.key, each.dispatched, dispatchEvent, dispatchEvent))
			}
		}
	}
	return found
}

// dashboardEditsHandled reports whether a workflow acts on the dashboard's
// edits, and whether one that does lets them through by its label: either it
// does not filter by the issue's labels at all, since the queue drops an edit
// of an issue without the dashboard's label itself, or it names the label,
// quoted like the calling workflow's names. A workflow that
// filters by the issue's labels and does not name it, as the example does once
// [dashboard] label is renamed, drops every ticked box.
func dashboardEditsHandled(root, label string) (acting, labelled bool) {
	entries, err := os.ReadDir(filepath.Join(root, Workflows))
	if err != nil {
		return false, false
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".yml") && !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, Workflows, entry.Name()))
		if err != nil || !ActsOnDashboardEdits(string(data)) {
			continue
		}
		acting = true
		text := string(data)
		if !strings.Contains(text, issueLabels) || strings.Contains(text, quoted(label)) {
			return true, true
		}
	}
	return acting, false
}

// issueLabels is the expression a workflow filters an issue's events by its
// labels with.
const issueLabels = "github.event.issue.labels"
