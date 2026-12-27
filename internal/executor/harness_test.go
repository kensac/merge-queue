package executor_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/executor"
	"github.com/kensac/merge-queue/v2/internal/fakegithub"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
	"github.com/kensac/merge-queue/v2/internal/gitrepo"
	"github.com/kensac/merge-queue/v2/internal/lanecommand"
	"github.com/kensac/merge-queue/v2/internal/statestore"
	"github.com/kensac/merge-queue/v2/internal/testutil"
)

// world is a repository on a fake GitHub, and the clone the queue runs in.
type world struct {
	t      *testing.T
	remote *testutil.Remote
	gh     *fakegithub.Fake
	config config.Config
	// toml is the configuration file config was parsed from.
	toml  string
	clock time.Time
	// output is what the last reconcile printed.
	output string
	// assumeLabelled is the dry run's --assume-labelled.
	assumeLabelled map[domain.PullRequestNumber]bool
	// notifier is the executor's [notify], when a test sets one.
	notifier executor.Notifier
	// filesAtFormation are the changed files of each batch's entries as the
	// reconcile that formed it read them (noteFilesOfNewBatches).
	filesAtFormation map[domain.BatchID]map[domain.PullRequestNumber][]string
	// dispatched: the last tick of the dashboard dispatched a reconcile.
	dispatched bool
}

const ci = "check"

// newWorld is a protected base requiring `check`, with the queue configured
// as in the example.
func newWorld(t *testing.T, toml string) *world {
	t.Helper()
	remote := testutil.NewRemote(t)
	gh := fakegithub.New(t, remote.Bare)
	gh.Protection = []string{ci}
	gh.WorkflowJobs["ci.yml"] = 4
	// Keys the test gives [checks] join the workflows every world has.
	checks := "[checks]\nworkflows = [\"ci.yml\"]\n"
	if before, after, found := strings.Cut(toml, "[checks]\n"); found {
		keys, rest, _ := strings.Cut(after, "\n[")
		checks += keys + "\n"
		toml = before
		if rest != "" {
			toml += "[" + rest
		}
	}
	c, err := config.ParseTOML(checks + toml)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range c.SecondStageChecks {
		gh.Protection = append(gh.Protection, string(name))
	}
	return &world{t: t, remote: remote, gh: gh, config: c, toml: checks + toml,
		filesAtFormation: map[domain.BatchID]map[domain.PullRequestNumber][]string{},
		clock:            time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// pullRequest opens pull request number on the base with files, its own checks
// passed, carrying labels.
func (w *world) openPullRequest(number int, files map[string]string, labels ...string) *fakegithub.PullRequest {
	w.t.Helper()
	head := w.remote.PullRequest(number, w.gh.Ref("main"), files)
	w.gh.Pass(head, ci)
	return w.gh.AddPullRequest(&fakegithub.PullRequest{Number: number, Head: head, Labels: labels})
}

// openStackedPullRequest opens a pull request stacked on another: built on
// its head and targeting its head branch.
func (w *world) openStackedPullRequest(number int, on *fakegithub.PullRequest, files map[string]string,
	labels ...string,
) *fakegithub.PullRequest {
	w.t.Helper()
	head := w.remote.PullRequest(number, on.Head, files)
	w.gh.Pass(head, ci)
	return w.gh.AddPullRequest(&fakegithub.PullRequest{Number: number, Head: head, Base: on.HeadRef, Labels: labels})
}

func (w *world) api(token string) *githubapi.Client {
	client := githubapi.New(token, fakegithub.Repository, w.gh.URL())
	client.Sleep = func(context.Context, time.Duration) error { return nil }
	return client
}

// fixedClock is a reconcile's clock: time stands still within it.
type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time                             { return c.now }
func (c fixedClock) Sleep(context.Context, time.Duration) error { return nil }

// executor is one reconcile's executor, as the action builds it on Actions
// with a pull request token, a minute after the last.
func (w *world) executor(dryRun bool) *executor.Executor {
	client := w.api("workflow-token")
	planner, err := domain.NewPlanner(w.config.Settings)
	if err != nil {
		w.t.Fatal(err)
	}
	w.clock = w.clock.Add(time.Minute)
	c := w.config
	return &executor.Executor{
		Planner: planner,
		GitHub: &githubapi.Repository{
			Client: client, PullRequestClient: w.api("pull-request-token"),
			Settings: githubapi.RepositorySettings{
				Base: c.Base, QueueLabels: c.QueueLabels(), BatchBranchPrefix: c.BatchBranchPrefix,
				RequirementSources: c.RequirementSources, FallbackRequirements: c.FallbackRequirements,
				CheckWorkflows: c.CheckWorkflows, RunnerConcurrency: c.RunnerConcurrency,
				ConcurrentBatches: c.ConcurrentBatches, AssumeLabelled: w.assumeLabelled,
				ReadChangedFiles: c.NeedsChangedFiles(),
			},
		},
		Git:                 gitrepo.New(w.remote.Clone, false),
		Store:               &statestore.Branch{API: client, Branch: c.StateBranch, Path: c.StatePath},
		Clock:               fixedClock{w.clock},
		Lanes:               lanecommand.Command{Command: c.LaneCommand, Dir: w.remote.Work},
		Notifier:            w.notifier,
		DryRun:              dryRun,
		MayLand:             true,
		CanOpenPullRequests: true,
	}
}

// run reconciles once and fails the test if the reconcile failed.
func (w *world) reconcileOK() {
	w.t.Helper()
	if failed := w.reconcile(); failed {
		w.t.Fatalf("the reconcile failed:\n%s", w.output)
	}
}

// reconcile reconciles once and reports whether it failed.
func (w *world) reconcile() bool {
	var out bytes.Buffer
	failed := w.executor(false).ReconcileAndReport(context.Background(), &out, nil)
	w.output = out.String()
	w.noteFilesOfNewBatches()
	return failed
}

// state is the saved state.
func (w *world) state() *domain.State {
	w.t.Helper()
	text := w.gh.StateFile()
	if text == "" {
		return domain.NewState()
	}
	state, err := domain.DecodeState([]byte(text + "\n"))
	if err != nil {
		w.t.Fatal(err)
	}
	return state
}

// batch is the batch in flight at index, failing the test if there is none.
func (w *world) batch(index int) *domain.Batch {
	w.t.Helper()
	state := w.state()
	if index >= len(state.Batches) {
		w.t.Fatalf("no batch %d in flight: %+v", index, state.Batches)
	}
	return state.Batches[index]
}

// commitsOnMain is the subjects of the commits the queue put on the base.
func (w *world) commitsOnMain() []string {
	w.t.Helper()
	log := testutil.Git(w.t, w.remote.Bare, "log", "--first-parent", "--format=%s", w.remote.Base+"..main")
	if log == "" {
		return nil
	}
	return strings.Split(log, "\n")
}

func (w *world) expectComment(number int, says string) {
	w.t.Helper()
	if comment := w.gh.Comment(number); !strings.Contains(comment, says) {
		w.t.Fatalf("#%d's status comment does not say %q:\n%s", number, says, comment)
	}
}

// Broken marks a file content that fails CI wherever it is in the tree.
const Broken = "BROKEN"

// Flaky in a file fails a candidate's first CI run, and only that one.
const Flaky = "FLAKY"

// ci runs CI on every open batch pull request that has not been tested yet,
// and finishes any rerun: the check fails where any file says Broken, and
// passes otherwise.
func (w *world) ci() { w.ciOn(func(int) bool { return true }) }

// ciOn runs CI on the open batch pull requests chosen, in any order.
func (w *world) ciOn(chosen func(number int) bool) {
	w.t.Helper()
	w.gh.FollowPushes()
	for _, number := range sortedPRs(w.gh) {
		pullRequest := w.gh.PullRequests[number]
		if !pullRequest.Batch || pullRequest.State != "OPEN" || !chosen(number) {
			continue
		}
		w.secondStage(pullRequest)
		if len(w.gh.Checks[pullRequest.Head]) == 0 {
			verdict := w.verdict(pullRequest.Head)
			if w.contains(pullRequest.Head, Flaky) {
				verdict = "failure" // flaky: fails the first run only
			}
			w.gh.SetCheck(pullRequest.Head, ci, verdict)
		} else {
			// A rerun the queue asked for.
			w.gh.Complete(pullRequest.Head, ci, w.verdict(pullRequest.Head))
		}
	}
}

// secondStage runs the second-stage checks the queue dispatched on a batch
// branch, once.
func (w *world) secondStage(batch *fakegithub.PullRequest) {
	for _, workflow := range w.config.SecondStageWorkflows {
		if !slices.Contains(w.gh.Dispatches, workflow+"@"+batch.HeadRef) {
			return
		}
	}
	for _, name := range w.config.SecondStageChecks {
		if !slices.ContainsFunc(w.gh.Checks[batch.Head], func(check *fakegithub.CheckRun) bool { return check.Name == string(name) }) {
			w.gh.SetCheck(batch.Head, string(name), w.verdict(batch.Head))
		}
	}
}

func (w *world) verdict(sha string) string {
	w.t.Helper()
	if w.contains(sha, Broken) {
		return "failure"
	}
	return "success"
}

// contains reports whether a commit's tree holds the marker.
func (w *world) contains(sha, marker string) bool {
	cmd := exec.Command("git", "grep", "--quiet", marker, sha)
	cmd.Dir = w.remote.Bare
	return cmd.Run() == nil
}

func sortedPRs(gh *fakegithub.Fake) []int {
	return slices.Sorted(maps.Keys(gh.PullRequests))
}

// settle alternates reconciles and CI until the queue is empty, for at most
// rounds rounds, and returns how many it took.
func (w *world) settle(rounds int) int {
	w.t.Helper()
	for round := 1; round <= rounds; round++ {
		w.reconcileOK()
		w.ci()
		w.invariants()
		if state := w.state(); len(state.Entries) == 0 && len(state.Batches) == 0 && !w.labelledOpen() {
			return round
		}
	}
	var batches []string
	for _, batch := range w.state().Batches {
		pullRequest := w.gh.BatchPullRequest(string(batch.Branch))
		description := fmt.Sprintf("batch %d %v on %s: candidate %s", batch.ID, batch.Entries, batch.BatchBase.Short(), batch.Candidate.Short())
		if pullRequest != nil {
			description += fmt.Sprintf(", pull request #%d %s at %.7s with checks", pullRequest.Number, pullRequest.State,
				pullRequest.Head)
			for _, check := range w.gh.Checks[pullRequest.Head] {
				description += fmt.Sprintf(" %s:%s/%s", check.Name, check.Status, check.Conclusion)
			}
		}
		batches = append(batches, description)
	}
	w.t.Fatalf("the queue did not settle in %d rounds: %+v\n%s\n%s\nmain at %.7s", rounds, w.state(), strings.Join(batches, "\n"),
		w.output, w.gh.Ref("main"))
	return rounds
}

func (w *world) labelledOpen() bool {
	for _, pullRequest := range w.gh.PullRequests {
		if pullRequest.State == "OPEN" && slices.ContainsFunc(pullRequest.Labels, func(label string) bool {
			return slices.Contains(w.config.QueueLabels(), domain.LabelName(label))
		}) {
			return true
		}
	}
	return false
}

// landedSubject is the subject of a landed entry's commit on the base: a
// squash's ends "(#N)", a merge's starts "Merge pull request #N".
var landedSubject = regexp.MustCompile(`\(#(\d+)\)$|^Merge pull request #(\d+) `)

// landedNumber is the pull request a subject on the base landed, or "".
func landedNumber(subject string) string {
	match := landedSubject.FindStringSubmatch(subject)
	if match == nil {
		return ""
	}
	return match[1] + match[2]
}

// invariants checks what must hold after every reconcile, whatever happened:
//
//   - the base only ever moved by fast-forward to a commit whose required
//     checks passed;
//   - no pull request landed twice;
//   - a pull request has at most one status comment, and one the queue
//     removed says why.
func (w *world) invariants() {
	w.t.Helper()
	previous := w.remote.Base
	for _, sha := range w.gh.Landings {
		if !w.gh.Passed(sha, ci) {
			w.t.Fatalf("the base moved to %s, whose required checks had not passed", sha[:7])
		}
		if testutilOK(w.remote.Bare, "merge-base", "--is-ancestor", previous, sha) != nil {
			w.t.Fatalf("the base moved from %s to %s, not by fast-forward", previous[:7], sha[:7])
		}
		previous = sha
	}
	seen := map[string]bool{}
	for _, subject := range w.commitsOnMain() {
		if number := landedNumber(subject); number != "" {
			if seen[number] {
				w.t.Fatalf("#%s landed twice: %v", number, w.commitsOnMain())
			}
			seen[number] = true
		}
	}
	w.landingsWereAskedOnlyForPassedCandidates()
	w.entriesLandedAtTheirHeads()
	w.batchesFormAChain()
	w.entriesAreInAtMostOneBatch()
	w.isolatedEntriesAreAlone()
	w.stacksAreBatchedInOrder()
	w.lanesNeverShareABatch()
	for _, number := range sortedPRs(w.gh) {
		var status []string
		for _, body := range w.gh.CommentsOn(number) {
			if strings.Contains(body, "<!-- merge-queue-status -->") {
				status = append(status, body)
			}
		}
		if len(status) > 1 {
			w.t.Fatalf("#%d has %d status comments", number, len(status))
		}
		if len(status) == 1 && strings.Contains(status[0], "removed from the queue") &&
			!removedForAReason.MatchString(status[0]) {
			w.t.Fatalf("#%d was removed without a reason:\n%s", number, status[0])
		}
	}
}

var removedForAReason = regexp.MustCompile(`removed from the queue: (` + strings.Join(reasons(), "|") + `)`)

func reasons() []string {
	var out []string
	for _, reason := range domain.WithdrawalReasons {
		out = append(out, regexp.QuoteMeta(reason.Text()))
	}
	for _, reason := range domain.EvictionReasons {
		out = append(out, regexp.QuoteMeta(reason.Text()))
	}
	return out
}

func testutilOK(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd.Run()
}

// landed is the pull requests whose commits are on the base, in order.
func (w *world) landed() []int {
	var out []int
	subjects := w.commitsOnMain()
	for _, subject := range slices.Backward(subjects) {
		if number := landedNumber(subject); number != "" {
			n, _ := strconv.Atoi(number)
			out = append(out, n)
		}
	}
	return out
}

func commandOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return string(out), err
}

// isolatedEntriesAreAlone checks that no batch holds an entry to isolate
// with any other.
func (w *world) isolatedEntriesAreAlone() {
	w.t.Helper()
	state := w.state()
	isolated := func(batch domain.BatchID, number domain.PullRequestNumber) bool {
		pullRequest := w.gh.PullRequests[int(number)]
		if pullRequest == nil {
			return false
		}
		if w.config.IsolateLabel != "" && slices.Contains(pullRequest.Labels, string(w.config.IsolateLabel)) {
			return true
		}
		if len(w.config.IsolatePaths) == 0 {
			return false
		}
		for _, file := range w.filesAtFormation[batch][number] {
			for _, pattern := range w.config.IsolatePaths {
				if domain.MatchPathGlob(pattern, file) {
					return true
				}
			}
		}
		return false
	}
	for _, batch := range state.Batches {
		if len(batch.Entries) > 1 && slices.ContainsFunc(batch.Entries, func(number domain.PullRequestNumber) bool {
			return isolated(batch.ID, number)
		}) {
			w.t.Fatalf("batch %d holds an entry to isolate with others: %v", batch.ID, batch.Entries)
		}
	}
}

// stackedOn is the pull request one targets the head branch of, or nil.
func (w *world) stackedOn(pullRequest *fakegithub.PullRequest) *fakegithub.PullRequest {
	if pullRequest == nil || pullRequest.Base == "main" {
		return nil
	}
	for _, parent := range w.gh.PullRequests {
		if parent.HeadRef == pullRequest.Base && parent.Number != pullRequest.Number {
			return parent
		}
	}
	return nil
}

// stacksAreBatchedInOrder checks that no batch tests a stacked entry ahead
// of the entry it is stacked on: one still queued is batched before it.
func (w *world) stacksAreBatchedInOrder() {
	w.t.Helper()
	state := w.state()
	position := map[int]int{}
	for _, batch := range state.Batches {
		for _, number := range batch.Entries {
			position[int(number)] = len(position)
		}
	}
	for number, at := range position {
		parent := w.stackedOn(w.gh.PullRequests[number])
		if parent == nil {
			continue
		}
		parentAt, batched := position[parent.Number]
		switch {
		case batched && parentAt > at:
			w.t.Fatalf("#%d is batched ahead of #%d, which it is stacked on", number, parent.Number)
		case !batched && state.Entries[domain.PullRequestNumber(parent.Number)] != nil:
			w.t.Fatalf("#%d is batched while #%d, which it is stacked on, is queued unbatched", number, parent.Number)
		}
	}
}

// stacksLandedInOrder checks that a stacked pull request landed only after
// the one it was opened stacked on (its base may since have been
// retargeted).
func (w *world) stacksLandedInOrder(landed []int, stackedOn map[int]int) {
	w.t.Helper()
	at := map[int]int{}
	for i, number := range landed {
		at[number] = i
	}
	for _, number := range landed {
		parent, stacked := stackedOn[number]
		if !stacked {
			continue
		}
		if parentAt, parentLanded := at[parent]; !parentLanded || parentAt > at[number] {
			w.t.Fatalf("#%d landed before #%d, which it is stacked on (landed %v)", number, parent, landed)
		}
	}
}

// noteFilesOfNewBatches notes, after a reconcile, the changed files it read of
// the entries of each batch it formed. What GitHub lists for a pull request
// can change later without a push: once the one it is stacked on lands as a
// squash and it is retargeted, its files include that one's too.
func (w *world) noteFilesOfNewBatches() {
	for _, batch := range w.state().Batches {
		if w.filesAtFormation[batch.ID] != nil {
			continue
		}
		files := map[domain.PullRequestNumber][]string{}
		for _, number := range batch.Entries {
			files[number] = w.gh.FilesServed[int(number)]
		}
		w.filesAtFormation[batch.ID] = files
	}
}

// lanesNeverShareABatch checks that every batch holds one lane's entries.
func (w *world) lanesNeverShareABatch() {
	w.t.Helper()
	if len(w.config.LanePaths) == 0 {
		return
	}
	state := w.state()
	for _, batch := range state.Batches {
		lanes := map[domain.Lane]bool{}
		for _, number := range batch.Entries {
			lanes[w.config.LaneOf(&domain.PullRequest{ChangedFiles: w.filesAtFormation[batch.ID][number]})] = true
		}
		if len(lanes) > 1 {
			w.t.Fatalf("batch %d holds entries of lanes %v: %v", batch.ID, lanes, batch.Entries)
		}
	}
}
