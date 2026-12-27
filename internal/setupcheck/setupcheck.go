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

// trigger matches an event as a trigger in any of the forms `on:` takes: a
// mapping key, a block or flow list item, or the bare value.
func trigger(event string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^\s*["']?on["']?\s*:\s*(?:` + event + `\s*$|\[[^\]]*\b` + event + `\b)` +
		`|^\s+(?:-\s*)?` + event + `\s*(?::|$)`)
}

var (
	dispatchTrigger = trigger("workflow_dispatch")
	commentTrigger  = trigger("issue_comment")
	// A step running the action in command mode.
	commandMode = regexp.MustCompile(`(?m)^\s+mode\s*:\s*["']?command["']?\s*(?:#.*)?$`)
)

// Dispatchable reports whether a workflow's text has a workflow_dispatch trigger.
func Dispatchable(text string) bool { return dispatchTrigger.MatchString(text) }

// HandlesCommands reports whether a workflow that receives comments applies
// them in command mode.
func HandlesCommands(text string) bool {
	return !commentTrigger.MatchString(text) || commandMode.MatchString(text)
}

var (
	onKey       = regexp.MustCompile(`^["']?on["']?\s*:\s*(.*)$`)
	issuesEntry = regexp.MustCompile(`^(\s+)(?:-\s*)?issues\s*(?::\s*(.*))?$`)
)

// ActsOnDashboardEdits reports whether a workflow triggers on edits of
// issues (issues, with edited among its types if it names any) and applies
// them in command mode, as the dashboard's boxes need.
func ActsOnDashboardEdits(text string) bool {
	if !commandMode.MatchString(text) {
		return false
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		match := onKey.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		if inline := strings.TrimSpace(match[1]); inline != "" && !strings.HasPrefix(inline, "#") {
			return regexp.MustCompile(`\bissues\b`).MatchString(inline)
		}
		// The block under on:, up to the next top-level key.
		for j := i + 1; j < len(lines) && (lines[j] == "" || strings.HasPrefix(lines[j], " ") ||
			strings.HasPrefix(strings.TrimSpace(lines[j]), "#")); j++ {
			entry := issuesEntry.FindStringSubmatch(lines[j])
			if entry == nil {
				continue
			}
			if inline := strings.TrimSpace(entry[2]); inline != "" && !strings.HasPrefix(inline, "#") {
				return inline == "{}" || strings.Contains(inline, "edited")
			}
			// Its types, if it names them, on the lines indented under it.
			for k := j + 1; k < len(lines) && (lines[k] == "" ||
				len(lines[k])-len(strings.TrimLeft(lines[k], " ")) > len(entry[1])); k++ {
				if strings.Contains(lines[k], "types") {
					block := lines[k]
					for m := k + 1; m < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[m]), "-"); m++ {
						block += lines[m]
					}
					return strings.Contains(block, "edited")
				}
			}
			return true
		}
		return false
	}
	return false
}

// Problems is what is wrong with the calling repository's setup; empty when
// nothing is. workflow is the calling workflow's path, or "".
func Problems(root string, c *config.Config, workflow string) []string {
	var found []string
	// Each problem names the key that names the workflow, where it is fixed,
	// and what goes wrong while it stands.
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
	for _, each := range named {
		for _, name := range each.workflows {
			if _, err := os.Stat(filepath.Join(root, Workflows, name)); err != nil {
				found = append(found, fmt.Sprintf("%s/%s, named in %s, does not exist", Workflows, name, each.key))
			}
		}
	}
	for _, each := range named {
		for _, name := range each.workflows {
			text, err := os.ReadFile(filepath.Join(root, Workflows, name))
			if each.dispatched != "" && err == nil && !Dispatchable(string(text)) {
				found = append(found, fmt.Sprintf("%s/%s (%s) is dispatched %s and has no workflow_dispatch trigger: "+
					"add `workflow_dispatch:` under its `on:`", Workflows, name, each.key, each.dispatched))
			}
		}
	}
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
		if !strings.Contains(text, "'"+each.name+"'") {
			found = append(found, fmt.Sprintf("%s does not filter events by '%s' (%s): its `if:` must name it, "+
				"quoted like that, or the events it filters by another name never start a reconcile",
				relative, each.name, each.key))
		}
	}
	return found
}

// dashboardEditsHandled reports whether a workflow acts on the dashboard's
// edits, and whether one that does lets them through by its label: either it
// does not filter by the issue's labels at all, since the queue drops an edit
// of an issue without the dashboard's label itself, or it names the label,
// quoted as a YAML string like the calling workflow's names. A workflow that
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
		if !strings.Contains(text, issueLabels) || strings.Contains(text, "'"+label+"'") {
			return true, true
		}
	}
	return acting, false
}

// issueLabels is the expression a workflow filters an issue's events by its
// labels with.
const issueLabels = "github.event.issue.labels"
