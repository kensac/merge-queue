package setupcheck_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The guides tell a reader what the queue will say, so they are checked
// against what it says: a message reworded in the code fails here until the
// guide that quotes it is reworded too.

// repositoryRoot is the repository's root from this package's directory,
// where tests run.
const repositoryRoot = "../.."

// The guides, from the repository's root.
const (
	gettingStarted  = "docs/getting-started.md"
	troubleshooting = "docs/troubleshooting.md"
)

// handWritten are the documents whose links are checked: the guides and the
// community files. The configuration reference is generated, and the README
// and the design have their own tests.
var handWritten = []string{
	gettingStarted, troubleshooting, "docs/README.md",
	"CONTRIBUTING.md", "SECURITY.md", "CODE_OF_CONDUCT.md",
}

func guideText(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repositoryRoot, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

// blockquote is a text as a Markdown blockquote, which is how the guides show a
// status comment.
func blockquote(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight("> "+line, " ")
	}
	return strings.Join(lines, "\n")
}

// The walkthrough shows each status comment a pull request gets on its way
// to landing. They are the golden files' text, so the comment a reader sees
// on their pull request is the one the guide showed them.
func TestGettingStartedShowsTheStatusCommentsTheQueueWrites(t *testing.T) {
	t.Parallel()
	guide := guideText(t, gettingStarted)
	for _, golden := range []string{"queued-waiting.md", "queued-ready.md", "queued-batch.md", "landed.md"} {
		comment := guideText(t, "internal/domain/testdata/"+golden)
		body, marked := strings.CutPrefix(comment, domain.StatusCommentMarker+"\n")
		if !marked {
			t.Fatalf("%s does not start with the status comment's marker", golden)
		}
		if !strings.Contains(guide, blockquote(body)) {
			t.Errorf("%s does not show the status comment of internal/domain/testdata/%s as it is:\n%s",
				gettingStarted, golden, blockquote(body))
		}
	}
}

// tomlBlock matches a configuration a guide shows.
var tomlBlock = regexp.MustCompile("(?ms)^```toml\n(.*?)^```$")

// A reader pastes a guide's configuration as it stands, so each one is a
// configuration the queue accepts.
func TestEveryConfigurationInTheGuidesLoads(t *testing.T) {
	t.Parallel()
	shown := 0
	for _, name := range []string{gettingStarted, troubleshooting} {
		for _, block := range tomlBlock.FindAllStringSubmatch(guideText(t, name), -1) {
			shown++
			path := filepath.Join(t.TempDir(), "merge-queue.toml")
			if err := os.WriteFile(path, []byte(block[1]), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := config.Load(path); err != nil {
				t.Errorf("%s shows a configuration the queue refuses: %v\n%s", name, err, block[1])
			}
		}
	}
	if shown == 0 {
		t.Fatal("the guides show no configuration")
	}
}

// varies stands, in a message the troubleshooting guide quotes, for the part
// that differs from one occurrence to the next.
const varies = "..."

// quotedMessages are the messages the troubleshooting guide quotes: its
// blockquote lines.
func quotedMessages(t *testing.T) []string {
	t.Helper()
	var messages []string
	for line := range strings.SplitSeq(guideText(t, troubleshooting), "\n") {
		if message, isQuote := strings.CutPrefix(line, "> "); isQuote {
			messages = append(messages, message)
		}
	}
	if len(messages) == 0 {
		t.Fatalf("%s quotes no message", troubleshooting)
	}
	return messages
}

// joinedLiterals matches the seam between two string literals joined with +,
// so a message written across lines reads as one.
var joinedLiterals = regexp.MustCompile(`"\s*\+\s*"`)

// messageSources is the text of everything that writes a message a user
// reads: the queue's code, the action and its scripts.
func messageSources(t *testing.T) string {
	t.Helper()
	var text strings.Builder
	for _, dir := range []string{"internal", "cmd", "scripts"} {
		err := filepath.WalkDir(filepath.Join(repositoryRoot, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := entry.Name()
			code := strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
			if entry.IsDir() || (!code && !strings.HasSuffix(name, ".sh")) {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			text.Write(data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	text.WriteString(guideText(t, "action.yml"))
	joined := joinedLiterals.ReplaceAllString(text.String(), "")
	return strings.ReplaceAll(joined, `\"`, `"`)
}

// Someone searching the guide for the line in front of them finds it only if
// the guide has the queue's words.
func TestTroubleshootingQuotesMessagesTheQueueWrites(t *testing.T) {
	t.Parallel()
	sources := messageSources(t)
	for _, message := range quotedMessages(t) {
		for part := range strings.SplitSeq(message, varies) {
			if part = strings.TrimSpace(part); part != "" && !strings.Contains(sources, part) {
				t.Errorf("%s quotes %q, and nothing the queue writes has %q: quote the message as it is now",
					troubleshooting, message, part)
			}
		}
	}
}

// reasonRow matches a row of the guide's table of departure reasons: its
// first cell is how the reason starts, as code.
var reasonRow = regexp.MustCompile("(?m)^\\| `([^`]+)` \\|")

// A pull request that leaves the queue is told why in one sentence. The
// guide says what to do about every one of them, and about no reason the
// queue no longer gives.
func TestTroubleshootingExplainsEveryDepartureReason(t *testing.T) {
	t.Parallel()
	var reasons []string
	for _, reason := range domain.WithdrawalReasons {
		reasons = append(reasons, reason.Text())
	}
	for _, reason := range domain.EvictionReasons {
		reasons = append(reasons, reason.Text())
	}
	var explained []string
	for _, row := range reasonRow.FindAllStringSubmatch(guideText(t, troubleshooting), -1) {
		explained = append(explained, row[1])
	}
	for _, reason := range reasons {
		if !slices.ContainsFunc(explained, func(start string) bool { return strings.HasPrefix(reason, start) }) {
			t.Errorf("%s has no row for the departure reason %q", troubleshooting, reason)
		}
	}
	for _, start := range explained {
		if !slices.ContainsFunc(reasons, func(reason string) bool { return strings.HasPrefix(reason, start) }) {
			t.Errorf("%s has a row for %q, which starts no departure reason", troubleshooting, start)
		}
	}
}

var (
	// guideLink matches a Markdown link's target.
	guideLink = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	// guideHeading matches a Markdown heading's text.
	guideHeading = regexp.MustCompile(`(?m)^#+ +(.+)$`)
	// droppedFromAnchor matches what GitHub drops from a heading to make its
	// anchor, once it is in lower case.
	droppedFromAnchor = regexp.MustCompile(`[^\p{L}\p{N} _-]`)
)

// headingAnchors are the anchors GitHub gives a document's headings: lower case,
// punctuation dropped, spaces as hyphens.
func headingAnchors(text string) []string {
	var found []string
	for _, match := range guideHeading.FindAllStringSubmatch(text, -1) {
		anchor := droppedFromAnchor.ReplaceAllString(strings.ToLower(match[1]), "")
		found = append(found, strings.ReplaceAll(anchor, " ", "-"))
	}
	return found
}

// A link to a file that moved, or to a heading that was reworded, leaves a
// reader who followed it nowhere.
func TestTheGuidesLinkOnlyToWhatExists(t *testing.T) {
	t.Parallel()
	for _, name := range handWritten {
		for _, match := range guideLink.FindAllStringSubmatch(guideText(t, name), -1) {
			target, anchor, _ := strings.Cut(match[1], "#")
			if strings.Contains(target, "://") {
				continue
			}
			linked := name
			if target != "" {
				linked = filepath.ToSlash(filepath.Join(filepath.Dir(name), target))
			}
			if _, err := os.Stat(filepath.Join(repositoryRoot, filepath.FromSlash(linked))); err != nil {
				t.Errorf("%s links to %s, which does not exist", name, match[1])
				continue
			}
			if anchor != "" && !slices.Contains(headingAnchors(guideText(t, linked)), anchor) {
				t.Errorf("%s links to %s, and %s has no heading with that anchor", name, match[1], linked)
			}
		}
	}
}

var (
	// policyEvents matches the events of the Actions policy the guide gives.
	policyEvents = regexp.MustCompile(`"allowed_events":\s*\[([^\]]*)\]`)
	// exampleOn matches the block under the example workflow's on:, up to the
	// next top-level key, and exampleEvent one event in it.
	exampleOn    = regexp.MustCompile(`(?m)^on:\n((?:(?: .*)?\n)+)`)
	exampleEvent = regexp.MustCompile(`(?m)^  ([a-z_]+):`)
)

// The policy the guide gives for a public repository is an allowlist: an
// event of the example workflow it leaves out is blocked once it is applied.
func TestTroubleshootingsPolicyAllowsEveryEventOfTheExampleWorkflow(t *testing.T) {
	t.Parallel()
	list := policyEvents.FindStringSubmatch(guideText(t, troubleshooting))
	if list == nil {
		t.Fatalf("%s has no allowed_events list", troubleshooting)
	}
	block := exampleOn.FindStringSubmatch(guideText(t, "examples/merge-queue.yml"))
	if block == nil {
		t.Fatal("examples/merge-queue.yml has no on: block")
	}
	events := exampleEvent.FindAllStringSubmatch(block[1], -1)
	if len(events) == 0 {
		t.Fatal("found no trigger under on: in examples/merge-queue.yml")
	}
	for _, event := range events {
		if !strings.Contains(list[1], `"`+event[1]+`"`) {
			t.Errorf("the example workflow triggers on %s, which the policy in %s does not allow", event[1], troubleshooting)
		}
	}
}
