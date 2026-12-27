package setupcheck_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/commands"
	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/setupcheck"
)

// A new user copies the README as it stands, and reads its messages to find
// out what went wrong. These tests hold what it shows to the code: its
// configurations load, its quickstart is a working setup, and the inputs,
// commands, labels and reasons it names are the ones that exist.

func document(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root(), filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

// fenced is the bodies of a document's code blocks in one language.
func fenced(text, language string) []string {
	block := regexp.MustCompile("(?ms)^```" + language + "\n(.*?)^```$")
	var bodies []string
	for _, match := range block.FindAllStringSubmatch(text, -1) {
		bodies = append(bodies, match[1])
	}
	return bodies
}

func TestEveryConfigurationInTheREADMELoads(t *testing.T) {
	t.Parallel()
	blocks := fenced(document(t, "README.md"), "toml")
	if len(blocks) == 0 {
		t.Fatal("README.md shows no configuration")
	}
	for _, block := range blocks {
		if _, err := config.ParseTOML(block); err != nil {
			t.Errorf("the README shows a configuration the queue refuses: %v\n%s", err, block)
		}
	}
}

// The quickstart is the README's first configuration and the example
// workflow, in a repository whose CI is ci.yml.
func TestTheQuickstartIsAWorkingSetup(t *testing.T) {
	t.Parallel()
	readme := document(t, "README.md")
	_, quickstart, found := strings.Cut(readme, "\n## Quickstart\n")
	if !found {
		t.Fatal("README.md has no Quickstart section")
	}
	blocks := fenced(quickstart, "toml")
	if len(blocks) == 0 {
		t.Fatal("the quickstart shows no configuration")
	}
	c := parse(t, blocks[0])
	dir := repository(t, map[string]string{"merge-queue.yml": caller(t), "ci.yml": "on: pull_request\n"})
	workflow := filepath.Join(dir, setupcheck.Workflows, "merge-queue.yml")
	if found := setupcheck.Problems(dir, c, workflow); len(found) > 0 {
		t.Errorf("the quickstart's setup has problems: %v", found)
	}
	// The quickstart writes the release's commit over the example's pin.
	if !strings.Contains(caller(t), "merge-queue@<commit> # ") {
		t.Error("examples/merge-queue.yml no longer pins the action as `merge-queue@<commit> # vX.Y.Z`, " +
			"which the quickstart's sed rewrites")
	}
	if !strings.Contains(readme, `sed "s|merge-queue@<commit> # .*|`) {
		t.Error("the quickstart no longer rewrites the example's `merge-queue@<commit> # vX.Y.Z` pin")
	}
}

// The labels the README tells people to add are the defaults.
func TestTheREADMENamesTheDefaultLabels(t *testing.T) {
	t.Parallel()
	readme := document(t, "README.md")
	defaults := config.Default()
	for _, label := range []domain.LabelName{
		defaults.QueueLabel, defaults.HotfixLabel, defaults.FreezeLabel, defaults.DashboardLabel,
	} {
		if !strings.Contains(readme, "`"+string(label)+"`") {
			t.Errorf("the README does not name the default label `%s`", label)
		}
	}
	if !strings.Contains(readme, "`"+defaults.PriorityLabelPrefix+"<level>`") {
		t.Errorf("the README does not show a priority label as `%s<level>`", defaults.PriorityLabelPrefix)
	}
}

func TestEveryCommandInTheREADMEIsOneTheQueueKnows(t *testing.T) {
	t.Parallel()
	shown := regexp.MustCompile("`(/queue(?: [a-z]+)?)").FindAllStringSubmatch(document(t, "README.md"), -1)
	if len(shown) == 0 {
		t.Fatal("the README shows no /queue command")
	}
	for _, match := range shown {
		if _, isCommand, err := commands.Parse(match[1]); !isCommand || err != nil {
			t.Errorf("the README shows %q, which the queue does not know: %v", match[1], err)
		}
	}
}

// actionInput is one row of the README's table of inputs.
var actionInput = regexp.MustCompile("(?m)^\\| `([a-z-]+)` \\| (\\S+) \\|")

func TestTheREADMEListsTheActionsInputsAndDefaults(t *testing.T) {
	t.Parallel()
	listed := map[string]string{}
	for _, row := range actionInput.FindAllStringSubmatch(document(t, "README.md"), -1) {
		listed[row[1]] = strings.Trim(row[2], "`")
	}
	inputs := actionInputs(t)
	for name, value := range inputs {
		documented, ok := listed[name]
		switch {
		case !ok:
			t.Errorf("the README does not list the action's input %s", name)
		case documented != value:
			t.Errorf("the README gives %s the default %q; action.yml gives it %q", name, documented, value)
		}
	}
	for name := range listed {
		if _, ok := inputs[name]; !ok {
			t.Errorf("the README lists an input %s that action.yml does not have", name)
		}
	}
}

// actionInputs is the action's inputs and their defaults as the README
// writes them: an expression without its braces, and no value as "empty".
func actionInputs(t *testing.T) map[string]string {
	t.Helper()
	text := document(t, "action.yml")
	start, end := strings.Index(text, "\ninputs:\n"), strings.Index(text, "\nruns:\n")
	if start < 0 || end < start {
		t.Fatal("action.yml has no inputs before runs")
	}
	name := regexp.MustCompile(`^  ([a-z-]+):$`)
	value := regexp.MustCompile(`^    default: (.*)$`)
	inputs := map[string]string{}
	current := ""
	for _, line := range strings.Split(text[start:end], "\n") {
		if match := name.FindStringSubmatch(line); match != nil {
			current = match[1]
			continue
		}
		match := value.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		written := strings.Trim(match[1], `'"`)
		written = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(written, "${{"), "}}"))
		if written == "" {
			written = "empty"
		}
		inputs[current] = written
	}
	if len(inputs) == 0 {
		t.Fatal("found no input with a default in action.yml")
	}
	return inputs
}

// removalRow is a troubleshooting row quoting why a pull request left the
// queue, as its status comment says it.
var removalRow = regexp.MustCompile("(?m)^\\| Removed: `([^`]+)`")

func TestEveryRemovalTheREADMEQuotesIsAReasonTheQueueGives(t *testing.T) {
	t.Parallel()
	var reasons []string
	for _, reason := range domain.WithdrawalReasons {
		reasons = append(reasons, reason.Text())
	}
	for _, reason := range domain.EvictionReasons {
		reasons = append(reasons, reason.Text())
	}
	quoted := removalRow.FindAllStringSubmatch(document(t, "README.md"), -1)
	if len(quoted) == 0 {
		t.Fatal("the README's troubleshooting quotes no removal")
	}
	for _, match := range quoted {
		if !slices.ContainsFunc(reasons, func(reason string) bool { return strings.Contains(reason, match[1]) }) {
			t.Errorf("the README quotes the removal %q, which is no reason the queue gives", match[1])
		}
	}
}

var (
	markdownLink = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	heading      = regexp.MustCompile(`(?m)^#{1,6} (.+)$`)
	notInAnchor  = regexp.MustCompile(`[^a-z0-9 _-]`)
)

// anchors is the anchors GitHub gives a document's headings: lower case,
// punctuation dropped, spaces as hyphens.
func anchors(text string) []string {
	var out []string
	for _, match := range heading.FindAllStringSubmatch(text, -1) {
		out = append(out, strings.ReplaceAll(notInAnchor.ReplaceAllString(strings.ToLower(match[1]), ""), " ", "-"))
	}
	return out
}

// A link to a file that moved, or to a heading that was reworded, is the
// first thing a reader following the README hits.
func TestEveryLinkInTheGuidesLeadsSomewhere(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"README.md", "docs/actions.md", "docs/maintaining.md"} {
		text := document(t, name)
		for _, match := range markdownLink.FindAllStringSubmatch(text, -1) {
			target, anchor, _ := strings.Cut(match[1], "#")
			if strings.Contains(target, "://") {
				continue
			}
			linked := name
			if target != "" {
				linked = filepath.ToSlash(filepath.Join(filepath.Dir(name), target))
			}
			if _, err := os.Stat(filepath.Join(root(), filepath.FromSlash(linked))); err != nil {
				t.Errorf("%s links to %s, which does not exist", name, match[1])
				continue
			}
			if anchor != "" && !slices.Contains(anchors(document(t, linked)), anchor) {
				t.Errorf("%s links to %s, and %s has no heading with that anchor", name, match[1], linked)
			}
		}
	}
}
