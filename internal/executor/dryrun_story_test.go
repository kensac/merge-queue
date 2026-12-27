package executor_test

// A dry run at every point of a queue's life: it changes nothing (as
// dryrun_test.go checks), and what it says it would write is what the
// reconcile after it writes.

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/fakegithub"
)

// reconcileWrites reconciles and returns what it wrote.
func (w *world) reconcileWrites() []string {
	w.t.Helper()
	report, err := w.executor(false).Reconcile(context.Background())
	if err != nil || len(report.Errors) > 0 {
		w.t.Fatalf("the reconcile failed: %v %v", err, report.Errors)
	}
	w.invariants()
	return report.Writes
}

// shortCommit is a commit as a write's description shortens it. A dry run
// and the reconcile after it build the same batch at different seconds, so
// its candidate commit differs between them.
var shortCommit = regexp.MustCompile(`\b[0-9a-f]{7}\b`)

const landingWrite = "fast-forward the base"

// headBranchDeletion is the deletion of a landed pull request's head branch,
// as its description goes on after the pull request.
const headBranchDeletion = "'s head branch "

// foretold is the part of a reconcile's writes a dry run before it can
// foretell: all of them, or those up to its first landing. A dry run does
// not move the base, so it plans on as if the landing had been refused.
//
// Deletions of head branches are left out. A head branch is deleted only if
// no open pull request targets it once the writes before it are made, and a
// dry run does not make them: it leaves standing the head branch of a pull
// request whose stacked pull request it would have retargeted first.
func foretold(writes []string) []string {
	out := make([]string, 0, len(writes))
	for _, write := range writes {
		if strings.Contains(write, headBranchDeletion) {
			continue
		}
		out = append(out, shortCommit.ReplaceAllString(write, "<commit>"))
		if strings.HasPrefix(write, landingWrite) {
			break
		}
	}
	return out
}

// dryRunThenReconcile is a dry run and the reconcile after it; it returns
// what the dry run said it would write.
func (w *world) dryRunThenReconcile() []string {
	w.t.Helper()
	would := w.dryRun()
	did := w.reconcileWrites()
	if want, got := foretold(did), foretold(would); !slices.Equal(got, want) {
		w.t.Fatalf("the dry run said it would:\n  %s\nand the reconcile after it did:\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	return would
}

func TestADryRunWritesNothingAndForetellsTheReconcileAtEveryPointOfAQueuesLife(t *testing.T) {
	t.Parallel()
	skipSweepIfShort(t)
	w := newWorld(t, "[dashboard]\nissue = true\n[priority]\nlevels = { high = 10 }\n"+
		"[checks]\nretries = 1\nretries_reason = \"CI has flaky tests\"\n")
	w.config.AfterLandingWorkflows = []string{"build.yml"}
	w.notifier = &countingNotifier{}
	// A first run (no state branch, no labels) over a stack whose first pull
	// request has auto-merge on, one that breaks CI, a flaky one and one
	// with a priority.
	first := w.openPullRequest(1, file("a.txt"), label)
	first.AutoMerge = true
	w.openStackedPullRequest(2, first, file("b.txt"), label)
	w.openPullRequest(3, map[string]string{"c.txt": Broken}, label)
	w.openPullRequest(4, map[string]string{"d.txt": Flaky + "\n"}, label)
	w.openPullRequest(5, file("e.txt"), label, "priority:high")
	// Numbered past the batch pull requests and the dashboard issue the
	// queue opens meanwhile.
	const hotfix = 40
	var would []string
	settled := false
	// As many rounds as the bisection of five entries with a retry and a
	// hotfix in between takes, and a few to spare.
	const rounds = 16
	for round := 1; round <= rounds && !settled; round++ {
		if round == 2 {
			w.openPullRequest(hotfix, file("f.txt"), "ready-to-merge:hotfix")
		}
		would = append(would, w.dryRunThenReconcile()...)
		w.ci()
		state := w.state()
		settled = len(state.Entries) == 0 && len(state.Batches) == 0 && !w.labelledOpen()
	}
	if !settled {
		t.Fatalf("the queue did not settle in %d rounds: %+v", rounds, w.state())
	}
	if got := w.landed(); !slices.Equal(slices.Sorted(slices.Values(got)), []int{1, 2, 4, 5, hotfix}) {
		t.Fatalf("landed = %v", got)
	}
	// The story is only worth its time while it shows a dry run every kind
	// of write a reconcile makes before a landing.
	w.wouldEach(would, "create label ", "push ", "open the pull request for ", landingWrite, "delete branch ",
		"write the status comment on ", "set merge-queue status ", "remove labels ", "write the dashboard issue",
		"turn off auto-merge on #1", "rerun workflow run ")
}

// wouldEach fails the test unless the dry runs said they would make a write
// of each kind, a kind being how its description starts.
func (w *world) wouldEach(would []string, kinds ...string) {
	w.t.Helper()
	for _, kind := range kinds {
		if !slices.ContainsFunc(would, func(write string) bool { return strings.HasPrefix(write, kind) }) {
			w.t.Errorf("no dry run was asked to %q; they would:\n  %s", kind, strings.Join(would, "\n  "))
		}
	}
}

// What follows a landing (closing the landed pull requests, deleting their
// branches, retargeting what was stacked on them, dispatching the workflows
// to run after it) a dry run only sees when the reconcile that landed
// stopped before saving the state. It foretells that too, and writes none
// of it.
func TestADryRunAfterALandingThatWasNotSavedForetellsTheRestAndWritesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	w.config.AfterLandingWorkflows = []string{"build.yml"}
	w.notifier = &countingNotifier{}
	// The second is stacked on #1 and queued after #1's batch formed, so it
	// is retargeted when #1 lands. It is numbered past the batch pull
	// request the queue opens meanwhile.
	const second = 20
	first := w.openPullRequest(1, file("a.txt"), label)
	w.reconcileOK()
	w.openStackedPullRequest(second, first, file("b.txt"), label)
	w.ci()
	landed := false
	w.gh.Fault = func(call fakegithub.Call, _ int) fakegithub.Failure {
		if landed {
			return fakegithub.Failure{Status: http.StatusInternalServerError}
		}
		landed = call.Method == http.MethodPatch && strings.HasSuffix(call.Path, "/git/refs/heads/main")
		return fakegithub.Failure{}
	}
	if failed := w.reconcile(); !failed || !landed {
		t.Fatalf("failed = %v, landed = %v: the reconcile was to stop after landing:\n%s", failed, landed, w.output)
	}
	w.gh.Fault = nil
	would := w.dryRunThenReconcile()
	w.wouldEach(would, "close #1", "retarget #20 ", "delete branch ", "dispatch build.yml ")
	w.ci()
	w.settle(3)
	if got := w.landed(); !slices.Equal(got, []int{1, second}) {
		t.Fatalf("landed = %v", got)
	}
}
