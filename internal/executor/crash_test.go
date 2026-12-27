package executor_test

// A reconcile stopped after each kind of write it makes.
//
// TestTheQueueRecoversFromAReconcileStoppingAfterAnyWrite (scenario_test.go)
// stops one reconcile, a landing followed by a new batch, after every one of
// its writes. The writes that reconcile never makes are stopped after here:
// those of a repository's first reconcile (its labels, the state branch, the
// dashboard issue), of a landing with a pull request stacked on what landed,
// of a retry and of an eviction. Each story stops only after the kinds of
// write no story before it made, so the sweep grows with the kinds of write
// and not with the length of the stories.

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
)

// crashStory is a queue up to the reconcile that is stopped, and where it
// must end up however that reconcile stopped.
type crashStory struct {
	name string
	toml string
	// before brings the world to just before the reconcile that is stopped.
	before func(w *world)
	// makes are kinds of write (writeKind) the stopped reconcile must make,
	// so a story that no longer reaches them fails instead of passing idly.
	makes []string
	// landed is the pull requests on the base once the queue settles.
	landed []int
	// after checks what else must hold once the queue settles.
	after func(w *world)
}

// stackedLater numbers a pull request opened after the queue opened batch
// pull requests and the dashboard issue, past the numbers those took.
const stackedLater = 30

var crashStories = []crashStory{
	{
		// No state branch, no labels, no dashboard issue; the pull request
		// has auto-merge on and its own checks still running.
		name: "the first reconcile of a repository",
		toml: "[dashboard]\nissue = true\n[priority]\nlevels = { high = 10 }\n[batching]\nown_checks = \"supersede\"\n",
		before: func(w *world) {
			head := w.remote.PullRequest(1, w.gh.Ref("main"), file("a.txt"))
			w.gh.SetCheck(head, ci, "pending")
			w.gh.AddPullRequest(&fakegithub.PullRequest{Number: 1, Head: head, Labels: []string{label}, AutoMerge: true})
		},
		makes: []string{
			"POST /repos/o/r/labels color,name", "POST /graphql query,variables", "POST /repos/o/r/actions/runs/N/cancel",
			"POST /repos/o/r/issues body,labels,title", "POST /repos/o/r/git/trees tree", "POST /repos/o/r/git/commits message,parents,tree",
			"POST /repos/o/r/git/refs ref,sha",
		},
		landed: []int{1},
		after: func(w *world) {
			dashboards := 0
			for _, issue := range w.gh.PullRequests {
				if issue.Issue && slices.Contains(issue.Labels, dashboardLabel) && issue.State == "OPEN" {
					dashboards++
				}
			}
			if dashboards != 1 {
				w.t.Fatalf("%d open dashboard issues, want 1", dashboards)
			}
			if w.gh.PullRequests[1].AutoMerge {
				w.t.Fatal("auto-merge was left on")
			}
		},
	},
	{
		// The second pull request is stacked on #1 and queued after #1's
		// batch formed: when #1 lands it is retargeted at the base, #1 is
		// closed, and the workflows to run after a landing are dispatched.
		name: "a landing under a stacked pull request",
		before: func(w *world) {
			w.config.AfterLandingWorkflows = []string{"build.yml"}
			first := w.openPullRequest(1, file("a.txt"), label)
			w.reconcileOK()
			w.openStackedPullRequest(stackedLater, first, file("b.txt"), label)
			w.ci()
		},
		makes: []string{
			"PATCH /repos/o/r/git/refs/heads/main force,sha", "PATCH /repos/o/r/pulls/N base", "PATCH /repos/o/r/pulls/N state",
			"POST /repos/o/r/actions/workflows/build.yml/dispatches ref", "PUT /repos/o/r/contents/state.json branch,content,message,sha",
		},
		landed: []int{1, stackedLater},
		after: func(w *world) {
			// #1 landed: it is told so and closed, though the reconcile
			// that landed it stopped after taking its label off.
			w.expectComment(1, "landed on main as ")
			if first := w.gh.PullRequests[1]; first.State == "OPEN" {
				w.t.Fatal("#1 landed and is still open")
			}
			if status := w.gh.StatusOf(w.gh.PullRequests[1].Head); status == nil || status.State != "success" {
				w.t.Fatalf("#1's merge-queue status = %+v", status)
			}
			if !slices.Contains(w.gh.Dispatches, "build.yml@main") {
				w.t.Fatalf("dispatches = %v, want build.yml after the landing", w.gh.Dispatches)
			}
			if base := w.gh.PullRequests[stackedLater].Base; base != "main" {
				w.t.Fatalf("#%d targets %s, want main", stackedLater, base)
			}
		},
	},
	{
		name: "a retry of a batch that failed",
		toml: "[checks]\nretries = 1\nretries_reason = \"CI has flaky tests\"\n",
		before: func(w *world) {
			w.openPullRequest(1, map[string]string{"a.txt": Flaky + "\n"}, label)
			w.reconcileOK()
			w.ci()
		},
		makes:  []string{"POST /repos/o/r/actions/runs/N/rerun-failed-jobs"},
		landed: []int{1},
		after: func(w *world) {
			// The answer to the rerun may be lost, never the retry: the
			// queue asks once and waits for it.
			if len(w.gh.Reruns) != 1 {
				w.t.Fatalf("reruns = %v, want one", w.gh.Reruns)
			}
		},
	},
	{
		name: "an eviction",
		before: func(w *world) {
			w.openPullRequest(1, map[string]string{"a.txt": Broken}, label)
			w.reconcileOK()
			w.ci()
		},
		makes: []string{"DELETE /repos/o/r/issues/N/labels/ready-to-merge", "DELETE /repos/o/r/git/refs/heads/merge-queue/batch-N"},
		after: func(w *world) {
			w.expectComment(1, "removed from the queue: "+string(domain.EvictedFailedAlone))
			if labels := w.gh.PullRequests[1].Labels; len(labels) != 0 {
				w.t.Fatalf("#1 kept its labels: %v", labels)
			}
			if status := w.gh.StatusOf(w.gh.PullRequests[1].Head); status == nil || status.State != "failure" {
				w.t.Fatalf("#1's merge-queue status = %+v", status)
			}
		},
	},
}

// variable is what differs between two writes of one kind: a number, or a
// commit.
var variable = regexp.MustCompile(`[0-9a-f]{40}|\d+`)

// writeKind is a write without what varies between two of its kind: its
// method, its path with numbers and commits as N, and the keys of its body
// (closing and retargeting a pull request are one path, and two kinds).
func writeKind(call fakegithub.Call) string {
	path, _, _ := strings.Cut(call.Path, "?")
	if unescaped, err := url.PathUnescape(path); err == nil {
		path = unescaped
	}
	kind := call.Method + " " + variable.ReplaceAllString(path, "N")
	var body map[string]json.RawMessage
	if json.Unmarshal([]byte(call.Body), &body) == nil && len(body) > 0 {
		kind += " " + strings.Join(slices.Sorted(maps.Keys(body)), ",")
	}
	return kind
}

// settleRounds bounds the reconciles a story gets to finish after the stopped
// one: one to redo it, one to land, one to land what was stacked, one more
// for a retry whose answer was lost, and a few to spare.
const settleRounds = 6

func TestTheQueueRecoversFromAReconcileStoppingAfterEachKindOfWrite(t *testing.T) {
	t.Parallel()
	skipSweepIfShort(t)
	faults := map[string]func(k int) func(fakegithub.Call, int) fakegithub.Failure{
		// stopAfterWrite counts the writes made, loseTheAnswerToWrite
		// numbers them from 0.
		"stops after":         func(k int) func(fakegithub.Call, int) fakegithub.Failure { return stopAfterWrite(k + 1) },
		"loses the answer to": loseTheAnswerToWrite,
	}
	swept := map[string]bool{}
	for _, story := range crashStories {
		// The reference: the writes the reconcile makes when nothing fails.
		reference := newWorld(t, story.toml)
		story.before(reference)
		before := len(reference.gh.Calls)
		reference.reconcileOK()
		var kinds []string
		for _, call := range reference.gh.Calls[before:] {
			if call.Write() {
				kinds = append(kinds, writeKind(call))
			}
		}
		for _, kind := range story.makes {
			if !slices.Contains(kinds, kind) {
				t.Fatalf("%s no longer makes the write %q; it makes:\n  %s", story.name, kind, strings.Join(kinds, "\n  "))
			}
		}
		for k, kind := range kinds {
			if swept[kind] {
				continue
			}
			swept[kind] = true
			for name, fault := range faults {
				t.Run(fmt.Sprintf("%s %s write %d (%s)", story.name, name, k, kind), func(t *testing.T) {
					t.Parallel()
					w := newWorld(t, story.toml)
					story.before(w)
					w.gh.Fault = fault(k)
					w.reconcile()
					w.gh.Fault = nil
					w.invariants()
					w.ci()
					w.settle(settleRounds)
					if got := w.landed(); !slices.Equal(got, story.landed) {
						t.Fatalf("landed = %v, want %v", got, story.landed)
					}
					if branches := w.batchBranches(); len(branches) != 0 {
						t.Fatalf("batch branches left behind: %v", branches)
					}
					story.after(w)
				})
			}
		}
	}
}
