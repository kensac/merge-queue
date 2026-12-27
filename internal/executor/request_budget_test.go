package executor_test

// The requests a reconcile sends. The workflow token has 1,000 an hour for
// a repository, the watch reconciles every few minutes, and the schedule
// reconciles a quiet queue all day: what a reconcile that finds nothing to
// do costs is what the queue costs. These tests pin it, and that it does
// not grow with the queue.

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/fakegithub"
)

// identifier is a commit or a number in a path: which commit or workflow run
// a request names does not matter to what a reconcile costs.
var identifier = regexp.MustCompile(`\b([0-9a-f]{40}|\d+)\b`)

// requestsSince is the requests the fake answered from call from on, sorted,
// each as "METHOD path" without the repository, the query or identifiers.
func (w *world) requestsSince(from int) []string {
	var out []string
	for _, call := range w.gh.Calls[from:] {
		path, _, _ := strings.Cut(call.Path, "?")
		path = strings.TrimPrefix(path, "/repos/"+fakegithub.Repository)
		out = append(out, call.Method+" "+identifier.ReplaceAllString(path, "N"))
	}
	slices.Sort(out)
	return out
}

// reconcileRequests reconciles once and returns the requests it sent.
func (w *world) reconcileRequests() []string {
	w.t.Helper()
	from := len(w.gh.Calls)
	w.reconcileOK()
	return w.requestsSince(from)
}

// emptyQueueReads is every request a reconcile of an empty queue sends, one
// for each thing the snapshot reads (docs/design.md, "Snapshot"), and no
// write: nothing changed, so not even the state is written.
var emptyQueueReads = []string{
	// The state.
	"GET /contents/state.json",
	// The check requirements, from each source of [checks] sources the
	// workflow token can ask: classic protection, and rulesets.
	"GET /branches/main/protection/required_status_checks",
	"GET /rules/branches/main",
	// The base head.
	"GET /git/ref/heads/main",
	// The open pull requests carrying a queue label, a page of them.
	"POST /graphql",
	// The queue's labels, on one page of the repository's.
	"GET /labels",
	// What freezes the queue.
	"GET /issues",
	// The batch branches.
	"GET /git/matching-refs/heads/merge-queue/batch-",
	// The capacity: the last successful workflow run of each of [checks]
	// workflows on the base, and its jobs.
	"GET /actions/workflows/ci.yml/runs",
	"GET /actions/runs/N/jobs",
}

// batchReads is what each batch testing adds: its candidate's check runs
// and commit statuses, and the open pull request of its batch branch.
var batchReads = []string{
	"GET /commits/N/check-runs",
	"GET /commits/N/status",
	"GET /pulls",
}

// idleReads is what a reconcile that changes nothing sends with batches
// batches testing.
func idleReads(batches int) []string {
	reads := slices.Clone(emptyQueueReads)
	for range batches {
		reads = append(reads, batchReads...)
	}
	slices.Sort(reads)
	return reads
}

func TestAReconcileOfAnEmptyQueueOnlyReads(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "")
	// The first reconcile creates the queue's labels and the state branch.
	w.reconcileOK()
	if w.gh.StateFile() == "" {
		t.Fatal("the first reconcile did not write the state")
	}
	if got, want := w.reconcileRequests(), idleReads(0); !slices.Equal(got, want) {
		t.Fatalf("an idle reconcile sent\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// With priority levels to look for and changed files to read (isolate_paths)
// a reconcile still sends what an empty queue's does, and three requests a
// batch testing: nothing an entry.
func TestAReconcilesRequestsDoNotGrowWithTheQueue(t *testing.T) {
	t.Parallel()
	sizes := []int{1, 10, 50}
	if testing.Short() {
		sizes = []int{1, 10}
	}
	w := newWorld(t, "[priority]\nlevels = { high = 10, low = -10 }\n"+
		"[batching]\nisolate_paths = [\"db/migrations/**\"]\n"+
		"[capacity]\nmax_batch_size = 4\nmax_batch_size_reason = \"to leave entries queued behind the batches\"\n")
	opened := 0
	for _, size := range sizes {
		for opened < size {
			opened++
			w.openPullRequest(opened, file(fmt.Sprintf("f%d.txt", opened)), label)
		}
		// One reconcile queues the new entries and forms the batches there
		// is capacity for, the next tells each entry of its batch's pull
		// request, and the one after finds nothing to do.
		w.reconcileOK()
		w.reconcileOK()
		got := w.reconcileRequests()
		state := w.state()
		if len(state.Entries) != size {
			t.Fatalf("%d entries queued, want %d", len(state.Entries), size)
		}
		if want := idleReads(len(state.Batches)); !slices.Equal(got, want) {
			t.Fatalf("with %d entries and %d batches testing, an idle reconcile sent\n%s\nwant\n%s",
				size, len(state.Batches), strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// Changed files come with the pull requests, a page of them. With pages of
// one, a pull request changing two files has more than came with it, and
// all of them are read: the one that isolates it is on the second page.
func TestChangedFilesPastTheFirstPageAreRead(t *testing.T) {
	t.Parallel()
	w := newWorld(t, "[batching]\nisolate_paths = [\"db/migrations/**\"]\n")
	w.gh.PageSize = 1
	w.openPullRequest(1, file("a.txt"), label)
	w.openPullRequest(2, map[string]string{"b.txt": "b\n", "db/migrations/001.sql": "create table t;\n"}, label)
	requests := w.reconcileRequests()
	if !strings.Contains(w.output, "before #2, which is tested alone: it changes db/migrations/001.sql") {
		t.Fatalf("#2 was not isolated:\n%s", w.output)
	}
	// #1's one file came with it; #2's two pages are both asked for.
	if got := countOf(requests, "GET /pulls/N/files"); got != 2 {
		t.Fatalf("%d requests for changed files, want #2's two pages:\n%s", got, strings.Join(requests, "\n"))
	}
}

func countOf(requests []string, request string) int {
	count := 0
	for _, sent := range requests {
		if sent == request {
			count++
		}
	}
	return count
}
