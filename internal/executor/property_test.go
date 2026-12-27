package executor_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/fakegithub"
)

// Randomised histories: pull requests open, queue, break CI, conflict,
// change workflows, get pushed to, unlabelled, labelled again, made drafts
// and closed, the base moves under the queue, CI runs get cancelled, and
// the queue is frozen and unfrozen, in an order each seed picks. After
// every reconcile the invariants hold (harness_test.go) and nothing landed
// while the queue was frozen, and once the events stop the queue empties
// with every pull request accounted for.
//
// A change is checked against a few fixed seeds, so the suite stays fast and
// a failure is the change's. A scheduled job explores many more from a
// random first seed:
//
//	MERGE_QUEUE_SEEDS=100 MERGE_QUEUE_FIRST_SEED=<n> go test -run TestRandomHistories ./internal/executor
//
// A failing subtest's name is its seed; rerun it alone with
// MERGE_QUEUE_FIRST_SEED=<seed> MERGE_QUEUE_SEEDS=1.
func TestRandomHistoriesKeepTheQueuesPromises(t *testing.T) {
	t.Parallel()
	skipSweepIfShort(t)
	seeds := 6
	seeds = environmentNumber(t, "MERGE_QUEUE_SEEDS", seeds)
	first := environmentNumber(t, "MERGE_QUEUE_FIRST_SEED", 0)
	for seed := first; seed < first+seeds; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			history(t, uint64(seed))
		})
	}
}

// skipSweepIfShort skips a sweep under -short. The sweeps (random histories,
// stopping after every write) exercise the queue's logic, which is the same
// on every system, so CI runs them in full on Linux and -short elsewhere,
// where only git and paths differ and every other scenario still runs.
func skipSweepIfShort(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("a sweep of the queue's logic: run in full without -short")
	}
}

// environmentNumber is a whole number from the environment, or otherwise.
func environmentNumber(t *testing.T, name string, otherwise int) int {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		return otherwise
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < 0 {
		t.Fatalf("%s=%q: want a whole number", name, value)
	}
	return number
}

const (
	// historyEvents is how many events one history holds: enough for
	// batches to form, fail, be bisected and land between them, and few
	// enough that six histories fit the suite's budget.
	historyEvents = 40
	// freezeEvents is how many events a freeze lasts on average: long
	// enough to see a reconcile or two (6 events in 23 are reconciles).
	freezeEvents = 6
)

func history(t *testing.T, seed uint64) {
	random := rand.New(rand.NewPCG(seed, 0x6d71))
	// Odd seeds land with merge commits, even ones squash.
	landing := "squash"
	if seed%2 == 1 {
		landing = "merge"
	}
	// Every other pair of seeds batches adaptively, isolates labelled pull
	// requests and changes to d.txt, and has priority levels.
	isolating := seed%4 >= 2
	batching, priority := "[batching]\n", ""
	if isolating {
		batching += "adaptive = true\nisolate_label = \"isolate\"\nisolate_paths = [\"d.txt\"]\n"
		priority = "[priority]\nlevels = { high = 5, low = -5 }\n"
	}
	// Seeds 4 to 7 of every 8 put a.txt and b.txt in one lane, c.txt in
	// another, and hold a batch for more entries: one lane waits while
	// another forms, with stacks across the two.
	lanes := ""
	if seed%8 >= 4 {
		lanes = "[lanes]\npaths = { ab = [\"a.txt\", \"b.txt\"], c = [\"c.txt\"] }\n"
		batching += "wait = \"5m\"\nwait_reason = \"share CI runs\"\n"
	}
	checks := ""
	// Seeds 2, 3, 6 and 7 of every 8 retry a failed batch once; some pull
	// requests are flaky, failing a batch's first run only.
	retries := seed%8 == 2 || seed%8 == 3 || seed%8 == 6 || seed%8 == 7
	if retries {
		checks += "retries = 1\nretries_reason = \"flaky\"\n"
	}
	// Odd seeds of every 4 from 1 land optimistically; seeds 4 to 7 of every
	// 8 wait one batch behind a failure.
	if seed%4 == 1 {
		checks += "optimistic = true\n"
	}
	if seed%8 >= 4 {
		checks += "pending_failure_depth = 1\npending_failure_depth_reason = \"flaky\"\n"
	}
	// Every third seed from 2 runs a second stage of checks.
	if seed%3 == 2 {
		checks += "second_stage_workflows = [\"e2e.yml\"]\nsecond_stage_checks = [\"e2e\"]\n"
	}
	w := newWorld(t, "[queue]\nlanding = \""+landing+"\"\n"+batching+priority+lanes+"[checks]\n"+checks)
	// next is the number GitHub gives the next pull request or issue: one
	// past every number taken, the batch pull requests' included.
	next := 1
	number := func() int {
		for taken := range w.gh.PullRequests {
			next = max(next, taken+1)
		}
		return next
	}
	files := []string{"a.txt", "b.txt", "c.txt", "shared.txt", "d.txt"}
	var queued []*fakegithub.PullRequest
	stackedOn := map[int]int{}
	pick := func() *fakegithub.PullRequest {
		if len(queued) == 0 {
			return nil
		}
		return queued[random.IntN(len(queued))]
	}
	// freeze is the open issue freezing the queue, if any.
	var freeze *fakegithub.PullRequest
	unfreeze := func() {
		// A freeze ends when its label comes off or its issue is closed.
		if random.IntN(2) == 0 {
			freeze.Labels = nil
		} else {
			freeze.State = "CLOSED"
		}
		freeze = nil
	}
	open := func() {
		next = number()
		content := map[string]string{files[random.IntN(len(files))]: fmt.Sprintf("change %d\n", next)}
		switch roll := random.IntN(20); {
		case roll < 3:
			content = map[string]string{fmt.Sprintf("bad%d.txt", next): Broken}
		case roll == 4 && retries:
			content = map[string]string{fmt.Sprintf("flaky%d.txt", next): Flaky}
		case roll == 3:
			content = map[string]string{".github/workflows/x.yml": "on: push\n"}
		}
		labels := []string{label}
		if random.IntN(6) == 0 {
			labels = []string{"ready-to-merge:hotfix"}
		}
		if isolating && random.IntN(5) == 0 {
			labels = append(labels, "isolate")
		}
		if isolating && random.IntN(3) == 0 {
			labels = append(labels, []string{"priority:high", "priority:low"}[random.IntN(2)])
		}
		if on := pick(); on != nil && on.State == "OPEN" && !on.Batch && random.IntN(3) == 0 {
			stackedOn[next] = on.Number
			queued = append(queued, w.openStackedPullRequest(next, on, content, labels...))
		} else {
			queued = append(queued, w.openPullRequest(next, content, labels...))
		}
		next++
	}
	for range historyEvents {
		// A freeze lasts a few events, so that most of a history still lands.
		if freeze != nil && random.IntN(freezeEvents) == 0 {
			unfreeze()
		}
		switch roll := random.IntN(23); {
		case roll < 6:
			open()
		case roll < 12:
			landings := len(w.gh.Landings)
			if freeze != nil {
				// CI finishes first, so the freeze has passed batches to hold.
				w.ci()
			}
			w.reconcileOK()
			w.invariants()
			if freeze != nil && len(w.gh.Landings) != landings {
				t.Fatalf("the base moved to %.7s while #%d froze the queue", w.gh.Landings[landings], freeze.Number)
			}
		case roll < 14:
			w.ci()
		case roll == 14:
			// CI finishes on some batches before others.
			w.ciOn(func(int) bool { return random.IntN(2) == 0 })
		case roll == 15:
			if pullRequest := pick(); pullRequest != nil && pullRequest.State == "OPEN" {
				pullRequest.Labels = nil
			}
		case roll == 16:
			if pullRequest := pick(); pullRequest != nil && pullRequest.State == "OPEN" {
				pullRequest.Head = w.remote.PullRequest(pullRequest.Number, pullRequest.Head, file(fmt.Sprintf("more%d.txt", pullRequest.Number)))
				w.gh.Pass(pullRequest.Head, ci)
			}
		case roll == 17:
			if pullRequest := pick(); pullRequest != nil && pullRequest.State == "OPEN" {
				pullRequest.State = "CLOSED"
			}
		case roll == 18:
			w.gh.Push("main", w.remote.Advance(file(fmt.Sprintf("outside%d.txt", random.IntN(1000)))))
		case roll == 19:
			for _, number := range sortedPRs(w.gh) {
				pullRequest := w.gh.PullRequests[number]
				if pullRequest.Batch && pullRequest.State == "OPEN" && len(w.gh.Checks[pullRequest.Head]) == 0 {
					w.gh.SetCheck(pullRequest.Head, ci, "cancelled")
					break
				}
			}
		case roll == 20:
			if freeze == nil {
				freeze = w.gh.AddIssue(number(), "Release freeze", string(w.config.FreezeLabel))
			}
		case roll == 21:
			// Labelled again after it left the queue, whatever took it out.
			if pullRequest := pick(); pullRequest != nil && pullRequest.State == "OPEN" && len(pullRequest.Labels) == 0 {
				pullRequest.Labels = []string{label}
			}
		case roll == 22:
			if pullRequest := pick(); pullRequest != nil && pullRequest.State == "OPEN" {
				pullRequest.Draft = true
			}
		}
	}
	if freeze != nil {
		unfreeze()
	}
	w.settle(30)
	landed := w.landed()
	w.stacksLandedInOrder(landed, stackedOn)
	stacked := 0
	for _, number := range landed {
		if testutilOK(w.remote.Bare, "merge-base", "--is-ancestor", "refs/pull/"+strconv.Itoa(number)+"/head^", "main") != nil {
			stacked++ // its parent commit is not on main: a squashed stack
		}
	}
	t.Logf("%d pull requests, %d landed (%d stacked on a squash) in %d landings, %d reruns", len(queued), len(landed),
		stacked, len(w.gh.Landings), len(w.gh.Reruns))
	for _, pullRequest := range queued {
		broken := strings.Contains(testOutput(t, w.remote.Bare, "show", pullRequest.Head), Broken)
		switch {
		case retries && strings.Contains(w.gh.Comment(pullRequest.Number), "failed again when tested on its own") && !broken &&
			!strings.Contains(testOutput(t, w.remote.Bare, "log", "-p", "main.."+pullRequest.Head), Broken):
			t.Fatalf("#%d was evicted for a flake, which a retry should have passed", pullRequest.Number)
		case slices.Contains(landed, pullRequest.Number):
			if broken {
				t.Fatalf("#%d landed although it breaks CI", pullRequest.Number)
			}
			if w.gh.PullRequests[pullRequest.Number].State == "OPEN" {
				t.Fatalf("#%d landed and is still open", pullRequest.Number)
			}
		case pullRequest.State == "CLOSED" && !strings.Contains(w.gh.Comment(pullRequest.Number), "landed"):
			// Closed by a person.
		case len(pullRequest.Labels) == 0 && w.gh.Comment(pullRequest.Number) == "":
			// Unlabelled before the queue saw it.
		default:
			if comment := w.gh.Comment(pullRequest.Number); !strings.Contains(comment, "removed from the queue") {
				t.Fatalf("#%d neither landed nor was removed with a reason:\n%s", pullRequest.Number, comment)
			}
		}
	}
}

func testOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := commandOutput(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
