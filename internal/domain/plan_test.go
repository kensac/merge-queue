package domain_test

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// The plan scenarios are the planner's specification: each sets up a State
// and a Snapshot, plans one reconcile with scripted outcomes for the steps
// (did the fast-forward go through, what did git build), and compares what
// was planned with testdata/plans/<scenario>.txt. Run with -update to
// rewrite them, and read the diff.
var update = flag.Bool("update", false, "rewrite the golden plans")

// fixture is a reconcile to plan. Commits are short readable names: the base
// head is "base", pull request n's head "hn", batch n's candidate "bn" and
// entry n's commit "cn".
type fixture struct {
	t        *testing.T
	settings domain.Settings
	state    *domain.State
	snapshot *domain.Snapshot
	// landings scripts what each fast-forward does; past its end, each
	// lands.
	landings []bool
	// leftOut scripts candidates git leaves out of a build.
	leftOut map[domain.PullRequestNumber]domain.LeftOut
	// buildFails makes every build fail.
	buildFails bool
}

func newFixture(t *testing.T) *fixture {
	return &fixture{
		t: t,
		settings: domain.Settings{
			Base: "main", QueueLabel: "ready-to-merge", HotfixLabel: "ready-to-merge:hotfix",
			BatchBranchPrefix: "merge-queue/batch-", Ordering: "priority-fifo", Formation: "greedy",
			DeleteHeadBranch: true, AfterLandingWorkflows: []string{"deploy.yml"},
			AdmissionRules: []*regexp.Regexp{regexp.MustCompile(`(?im)^co-authored-by:`)},
		},
		state: domain.NewState(),
		snapshot: &domain.Snapshot{
			Repository: "o/r", Requirements: []domain.CheckRequirement{{Name: "check"}},
			PullRequests: map[domain.PullRequestNumber]*domain.PullRequest{}, BaseHead: "base",
			BatchVerdicts: map[domain.BatchID]domain.Verdict{}, OpenBatchPullRequests: map[domain.BranchName]bool{},
			Capacity: 1, CapacityReason: "test", Now: "2026-01-01T00:10:00+00:00",
		},
		leftOut: map[domain.PullRequestNumber]domain.LeftOut{},
	}
}

var (
	passed  = domain.Verdict{Outcome: domain.Passed}
	pending = domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"check"}}
	// failed is a failure the queue cannot rerun: its check ran outside
	// Actions.
	failed = domain.Verdict{
		Outcome: domain.Failed, Failed: []domain.CheckName{"check"},
		Newest: map[domain.CheckName]domain.Check{"check": {
			Name: "check", State: domain.CheckFailed, Link: "https://ci.example/check/41",
		}},
	}
)

// failedOnActions is a failure the queue can rerun: its check ran on Actions.
var failedOnActions = domain.Verdict{
	Outcome: domain.Failed, Failed: []domain.CheckName{"check"},
	Newest: map[domain.CheckName]domain.Check{"check": {
		Name: "check", State: domain.CheckFailed, Link: "https://github.com/o/r/actions/runs/40/job/41", CheckRun: 41,
	}},
}

// onActions is a required check that ran on Actions: check run checkRun, a
// job of workflow run workflowRun.
type onActions struct {
	name                  domain.CheckName
	workflowRun, checkRun int
}

// endedOnActions is the verdict on checks that all ran on Actions and ended
// in state: failed, or cancelled (and so pending).
func endedOnActions(state domain.CheckState, checks ...onActions) domain.Verdict {
	verdict := domain.Verdict{
		Outcome: domain.Failed, Newest: map[domain.CheckName]domain.Check{},
	}
	for _, check := range checks {
		link := fmt.Sprintf("https://github.com/o/r/actions/runs/%d/job/%d", check.workflowRun, check.checkRun)
		verdict.Newest[check.name] = domain.Check{
			Name: check.name, State: state, Link: link, CheckRun: domain.CheckRunID(check.checkRun),
		}
		if state == domain.CheckCancelled {
			verdict.Outcome = domain.Pending
			verdict.Pending = append(verdict.Pending, check.name)
			verdict.Cancelled = append(verdict.Cancelled, check.name)
		} else {
			verdict.Failed = append(verdict.Failed, check.name)
		}
	}
	return verdict
}

// going marks workflow runs as not completed.
func (f *fixture) going(workflowRuns ...domain.WorkflowRunID) {
	f.snapshot.WorkflowRunsGoing = map[domain.WorkflowRunID]bool{}
	for _, run := range workflowRuns {
		f.snapshot.WorkflowRunsGoing[run] = true
	}
}

// requiring makes the named checks the required ones.
func (f *fixture) requiring(names ...domain.CheckName) {
	f.snapshot.Requirements = nil
	for _, name := range names {
		f.snapshot.Requirements = append(f.snapshot.Requirements, domain.CheckRequirement{Name: name})
	}
}

func cancelledBy(link string) domain.Verdict {
	check := domain.Check{Name: "check", State: domain.CheckCancelled, Link: link, CheckRun: 41}
	return domain.Verdict{
		Outcome: domain.Pending, Pending: []domain.CheckName{"check"}, Cancelled: []domain.CheckName{"check"},
		Newest: map[domain.CheckName]domain.Check{"check": check},
	}
}

// pullRequest is open pull request n into main, labelled with the queue
// label, its own checks passed; change adjusts it.
func (f *fixture) pullRequest(n int, change ...func(*domain.PullRequest)) *domain.PullRequest {
	pullRequest := &domain.PullRequest{
		Number: domain.PullRequestNumber(n), State: domain.PullRequestOpen,
		Head: domain.CommitSHA(fmt.Sprintf("h%d", n)), HeadBranch: domain.BranchName(fmt.Sprintf("branch-%d", n)),
		HeadRepository: "o/r", BaseBranch: "main", Labels: []domain.LabelName{"ready-to-merge"},
		Title: fmt.Sprintf("Change %d", n), Author: "someone", OwnVerdict: passed,
	}
	for _, apply := range change {
		apply(pullRequest)
	}
	f.snapshot.PullRequests[pullRequest.Number] = pullRequest
	return pullRequest
}

// queued is entries already queued at their pull requests' heads, in order,
// each with its open labelled pull request unless one was set up.
func (f *fixture) queued(numbers ...int) {
	for i, n := range numbers {
		number := domain.PullRequestNumber(n)
		f.state.Entries[number] = &domain.Entry{
			PullRequest: number, QueuedHead: domain.CommitSHA(fmt.Sprintf("h%d", n)),
			QueuedAt: fmt.Sprintf("2026-01-01T00:00:%02d+00:00", i),
		}
		if f.snapshot.PullRequests[number] == nil {
			f.pullRequest(n)
		}
		if base := f.snapshot.PullRequests[number].BaseBranch; strings.HasPrefix(string(base), "branch-") {
			f.state.Entries[number].StackedOnHead = domain.CommitSHA("h" + strings.TrimPrefix(string(base), "branch-"))
		}
	}
}

// batch is a batch already testing the entries, built on the candidate of
// the batch before it (or the base head), with an open batch pull request.
func (f *fixture) batch(verdict *domain.Verdict, numbers ...int) *domain.Batch {
	id := f.state.NextBatchID
	f.state.NextBatchID++
	batchBase := f.snapshot.BaseHead
	if len(f.state.Batches) > 0 {
		batchBase = f.state.Batches[len(f.state.Batches)-1].Candidate
	}
	batch := &domain.Batch{
		ID: id, Branch: f.settings.BatchBranch(id), BatchBase: batchBase,
		Candidate: domain.CommitSHA(fmt.Sprintf("b%d", id)), CreatedAt: "2026-01-01T00:05:00+00:00",
		EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{},
	}
	for _, n := range numbers {
		batch.Entries = append(batch.Entries, domain.PullRequestNumber(n))
		batch.EntryCommits[domain.PullRequestNumber(n)] = domain.CommitSHA(fmt.Sprintf("c%d", n))
	}
	f.state.Batches = append(f.state.Batches, batch)
	f.snapshot.OpenBatchPullRequests[batch.Branch] = true
	f.snapshot.BatchBranches = append(f.snapshot.BatchBranches, batch.Branch)
	if verdict != nil {
		f.snapshot.BatchVerdicts[id] = *verdict
	}
	return batch
}

// plan plans the reconcile the way the executor steps it, with the scripted
// outcomes, and returns the plan and its transcript.
func (f *fixture) plan() (domain.Plan, string) {
	f.t.Helper()
	planner, err := domain.NewPlanner(f.settings)
	if err != nil {
		f.t.Fatal(err)
	}
	before := f.state.Clone()
	r := planner.Begin(f.state, f.snapshot)
	outcomes := map[int]string{}
	r.AdmitAndWithdraw()
	for landing := r.NextLanding(); landing != nil; landing = r.NextLanding() {
		landed := true
		if len(f.landings) > 0 {
			landed, f.landings = f.landings[0], f.landings[1:]
		}
		outcomes[len(r.Actions())-1] = map[bool]string{true: "landed", false: "refused by protection"}[landed]
		r.RecordLanding(landed)
	}
	r.PreemptForHotfix()
	for build := r.NextBatch(); build != nil; build = r.NextBatch() {
		index := len(r.Actions()) - 1
		if f.buildFails {
			outcomes[index] = "failed"
			r.RecordBuildFailed()
			continue
		}
		outcome := domain.BuildOutcome{
			Candidate: build.BatchBase, EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{},
			LeftOut: map[domain.PullRequestNumber]domain.LeftOut{},
		}
		for _, candidate := range build.Candidates {
			if leftOut, ok := f.leftOut[candidate.Entry]; ok {
				outcome.LeftOut[candidate.Entry] = leftOut
				continue
			}
			outcome.Applied = append(outcome.Applied, candidate.Entry)
			outcome.EntryCommits[candidate.Entry] = domain.CommitSHA(fmt.Sprintf("c%d", candidate.Entry))
		}
		if len(outcome.Applied) > 0 {
			outcome.Candidate = domain.CommitSHA(fmt.Sprintf("b%d", build.Batch))
		}
		outcomes[index] = fmt.Sprintf("applied %s", domain.Numbers(outcome.Applied))
		if len(outcome.Applied) == 0 {
			outcomes[index] = "applied nothing"
		}
		r.RecordBatchBuilt(outcome)
	}
	plan := r.Finish()
	encoded, _ := f.state.Encode()
	original, _ := before.Encode()
	if string(encoded) != string(original) {
		f.t.Fatal("planning changed the state it was given")
	}
	return plan, transcript(plan, outcomes)
}

func transcript(plan domain.Plan, outcomes map[int]string) string {
	var b strings.Builder
	b.WriteString("events:\n")
	if len(plan.Events) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, event := range plan.Events {
		fmt.Fprintf(&b, "  - %s\n", event.Describe())
	}
	b.WriteString("actions:\n")
	if len(plan.Actions) == 0 {
		b.WriteString("  (none)\n")
	}
	for index, action := range plan.Actions {
		fmt.Fprintf(&b, "  - %s", action.Describe())
		switch act := action.(type) {
		case domain.WriteStatusComment:
			headline, _, _ := strings.Cut(strings.TrimPrefix(act.Body, domain.StatusCommentMarker+"\n"), "\n")
			fmt.Fprintf(&b, ": %s", headline)
		case domain.SetCommitStatus:
			fmt.Fprintf(&b, ": %s", act.Description)
		case domain.DeleteBranch:
			fmt.Fprintf(&b, " (%s)", act.Why)
		}
		if outcome, ok := outcomes[index]; ok {
			fmt.Fprintf(&b, " -> %s", outcome)
		}
		b.WriteString("\n")
	}
	state := plan.State
	fmt.Fprintf(&b, "state:\n  next batch: %d\n", state.NextBatchID)
	for _, flake := range state.Flakes {
		fmt.Fprintf(&b, "  flake: %s on batch %d (%s) at %s\n", flake.Check, flake.Batch, domain.Numbers(flake.Entries), flake.At)
	}
	if state.AdaptiveSize != nil {
		fmt.Fprintf(&b, "  adaptive size: %d\n", *state.AdaptiveSize)
	}
	for _, number := range state.QueuedEntries() {
		entry := state.Entries[number]
		fmt.Fprintf(&b, "  entry %s: queued head %s, priority %d", number, entry.QueuedHead, entry.Priority)
		if entry.SizeLimit != nil {
			fmt.Fprintf(&b, ", size limit %d", *entry.SizeLimit)
		}
		if entry.StackedOnHead != "" {
			fmt.Fprintf(&b, ", stacked on %s", entry.StackedOnHead)
		}
		if entry.OwnChecksSuperseded {
			b.WriteString(", own checks superseded")
		}
		if batch := state.BatchHolding(number); batch != nil {
			fmt.Fprintf(&b, ", in batch %d", batch.ID)
		}
		b.WriteString("\n")
	}
	for _, batch := range state.Batches {
		fmt.Fprintf(&b, "  batch %d: %s on %s, candidate %s", batch.ID, domain.Numbers(batch.Entries),
			batch.BatchBase, batch.Candidate)
		if batch.Attempt() > 1 {
			fmt.Fprintf(&b, ", attempt %d", batch.Attempt())
		}
		if batch.Retries > 0 {
			fmt.Fprintf(&b, ", %d retries of %v", batch.Retries, batch.FlakyCandidates)
		}
		if len(batch.RerunChecks) > 0 {
			fmt.Fprintf(&b, ", reran cancelled check runs %v", batch.RerunChecks)
		}
		if len(batch.RetriedChecks) > 0 {
			fmt.Fprintf(&b, ", retried check runs %v", batch.RetriedChecks)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// golden compares a transcript with testdata/plans/<name>.txt.
// fileName is a plan's name as a golden file's: letters, digits and hyphens
// only, since a file the module proxy refuses (an apostrophe, say) breaks
// go install for everyone (TestEveryTrackedFileCanBeInTheModuleZip).
func fileName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == ' ':
			return '-'
		case r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9':
			return r
		}
		return -1
	}, name)
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "plans", name+".txt")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	}
	if got != string(want) {
		t.Fatalf("the plan differs from %s (run with -update and read the diff):\n%s", path, got)
	}
}

// scenarios, each a golden plan. --------------------------------------------

var scenarios = map[string]func(f *fixture){
	// Admission and withdrawal.
	"a labelled pull request is queued at its head and batched": func(f *fixture) {
		f.pullRequest(1)
	},
	"an unlabelled pull request is not queued": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.Labels = nil })
	},
	"the hotfix label alone queues with priority": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.Labels = []domain.LabelName{"ready-to-merge:hotfix"} })
	},
	"a draft is refused and unlabelled": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.Draft = true })
	},
	"a pull request into another branch is refused": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.BaseBranch = "release" })
	},
	"a pull request whose own checks failed is evicted on arrival": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.OwnVerdict = failed })
	},
	"a pull request breaking an admission rule is evicted on arrival": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.Body = "x\nCo-Authored-By: a <b@c>" })
	},
	"pending own checks queue but are not batched": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.OwnVerdict = pending })
	},
	"pending own checks are batched alongside when own checks are concurrent": func(f *fixture) {
		f.settings.OwnChecks = domain.OwnChecksConcurrent
		f.pullRequest(1, func(p *domain.PullRequest) { p.OwnVerdict = pending })
	},
	"a batched entry whose own checks failed is evicted and abandons its batch": func(f *fixture) {
		f.settings.OwnChecks = domain.OwnChecksConcurrent
		f.queued(1)
		f.batch(&pending, 1)
		f.snapshot.PullRequests[1].OwnVerdict = failed
	},
	"superseded own checks that then fail do not evict their entry": func(f *fixture) {
		f.settings.OwnChecks = domain.OwnChecksSupersede
		f.queued(1)
		f.state.Entries[1].OwnChecksSuperseded = true
		f.batch(&pending, 1)
		f.snapshot.PullRequests[1].OwnVerdict = failed
	},
	"superseded own checks still going are cancelled once batched": func(f *fixture) {
		f.settings.OwnChecks = domain.OwnChecksSupersede
		f.snapshot.Capacity = 2
		f.pullRequest(1, func(p *domain.PullRequest) { p.OwnVerdict = pending })
		f.pullRequest(2)
	},
	"an entry whose pull request is gone is withdrawn as closed": func(f *fixture) {
		f.queued(1)
		delete(f.snapshot.PullRequests, 1)
	},
	"an entry whose pull request merged elsewhere is withdrawn as closed": func(f *fixture) {
		f.queued(1)
		f.snapshot.PullRequests[1].State = domain.PullRequestMerged
	},
	"an unlabelled entry is withdrawn and keeps no label to remove": func(f *fixture) {
		f.queued(1)
		f.snapshot.PullRequests[1].Labels = nil
	},
	"a push withdraws an entry": func(f *fixture) {
		f.queued(1)
		f.snapshot.PullRequests[1].Head = "h1new"
	},
	"an entry whose own checks failed is evicted": func(f *fixture) {
		f.queued(1)
		f.snapshot.PullRequests[1].OwnVerdict = failed
	},
	"a departing entry abandons its batch and every batch built on it": func(f *fixture) {
		f.snapshot.Capacity = 3
		f.queued(1, 2, 3)
		f.batch(&pending, 1)
		f.batch(&pending, 2)
		f.snapshot.PullRequests[1].Head = "h1new"
	},
	// Landing.
	"a passed first batch lands": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
	},
	"under the merge landing a passed batch lands and GitHub marks its pull requests merged": func(f *fixture) {
		f.settings.LandingStyle = domain.MergeLanding
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
	},
	// Priorities.
	"a higher priority level is served first, a negative one last": func(f *fixture) {
		f.settings.PriorityLevels = map[string]int{"high": 2, "low": -1}
		f.settings.PriorityLabelPrefix = "priority:"
		f.pullRequest(1, func(p *domain.PullRequest) { p.Labels = append(p.Labels, "priority:low") })
		f.pullRequest(2)
		f.pullRequest(3, func(p *domain.PullRequest) { p.Labels = append(p.Labels, "priority:high") })
		f.snapshot.Capacity = 3
		f.settings.MaxBatchSize = 1
	},
	"a priority label is matched without regard to case": func(f *fixture) {
		f.settings.PriorityLevels = map[string]int{"P0": 10}
		f.settings.PriorityLabelPrefix = "priority:"
		f.pullRequest(1)
		f.pullRequest(2, func(p *domain.PullRequest) { p.Labels = append(p.Labels, "Priority:p0") })
		f.pullRequest(3, func(p *domain.PullRequest) { p.Labels = append(p.Labels, "priority:P0") })
		f.snapshot.Capacity = 3
		f.settings.MaxBatchSize = 1
	},
	"a priority label changed while queued reorders the queue": func(f *fixture) {
		f.settings.PriorityLevels = map[string]int{"high": 2}
		f.settings.PriorityLabelPrefix = "priority:"
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = append(f.snapshot.PullRequests[2].Labels, "priority:high")
		f.settings.MaxBatchSize = 1
	},
	"a missing priority label is created": func(f *fixture) {
		f.settings.PriorityLevels = map[string]int{"high": 2}
		f.settings.PriorityLabelPrefix = "priority:"
		f.snapshot.MissingLabels = []domain.LabelName{"priority:high"}
	},
	"a priority level is held for more entries like any other": func(f *fixture) {
		f.settings.PriorityLevels = map[string]int{"high": 100}
		f.settings.PriorityLabelPrefix = "priority:"
		f.settings.BatchWait = 15 * time.Minute
		f.queued(1)
		f.snapshot.PullRequests[1].Labels = append(f.snapshot.PullRequests[1].Labels, "priority:high")
	},
	"a hotfix is served before the highest priority level": func(f *fixture) {
		f.settings.PriorityLevels = map[string]int{"high": 100}
		f.settings.PriorityLabelPrefix = "priority:"
		f.settings.MaxBatchSize = 1
		f.pullRequest(1, func(p *domain.PullRequest) { p.Labels = append(p.Labels, "priority:high") })
		f.pullRequest(2, func(p *domain.PullRequest) { p.Labels = []domain.LabelName{"ready-to-merge:hotfix"} })
	},

	// Stacks.
	"a pull request stacked on a queued one is queued behind it": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" }, func(p *domain.PullRequest) {
			p.Labels = []domain.LabelName{"ready-to-merge:hotfix"}
		})
		f.pullRequest(1)
		f.snapshot.Capacity = 3
		f.settings.MaxBatchSize = 1
	},
	"a pull request stacked on one not queued is refused": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.Labels = nil })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
	},
	"a pull request stacked on one closed without landing is refused": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.State = domain.PullRequestClosed; p.Labels = nil })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
	},
	"two pull requests stacked on each other are both refused": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.BaseBranch = "branch-2" })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
	},
	"a stacked entry waits for the one it is stacked on to be ready": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.OwnVerdict = domain.Verdict{Outcome: domain.Pending} })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2)
	},
	"a pull request stacked on one that landed is retargeted and queued on its landed head": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.State = domain.PullRequestClosed; p.Labels = nil })
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.state.Landed = []domain.LandedEntry{{PullRequest: 1, Head: "h1"}}
	},
	"a stack is batched together in order": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(2, 1)
	},
	"an entry leaving the queue withdraws the entries stacked on it": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.pullRequest(3, func(p *domain.PullRequest) { p.BaseBranch = "branch-2" })
		f.queued(1, 2, 3)
		f.snapshot.PullRequests[1].Labels = nil
	},
	"a landing retargets the pull requests stacked on it before deleting its branch": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2)
		f.batch(&passed, 1)
	},
	"a stack landing together closes both before deleting their branches": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
	},

	// Retries, flakes and failing fast.
	"a failed batch is rerun in case it is flaky": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1, 2)
		f.batch(&failedOnActions, 1, 2)
	},
	"a batch that fails again after its retries is bisected": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1, 2)
		f.batch(&failedOnActions, 1, 2).Retries = 1
	},
	"a failed check whose retry is going waits for the retry": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1)
		batch := f.batch(&failedOnActions, 1)
		batch.Retries, batch.RetriedChecks, batch.FlakyCandidates = 1, []domain.CheckRunID{41}, []domain.CheckName{"check"}
		f.going(40)
	},
	"a failed check whose retry is going is not retried again": func(f *fixture) {
		f.settings.FailedCheckRetries = 2
		f.queued(1)
		batch := f.batch(&failedOnActions, 1)
		batch.Retries, batch.RetriedChecks, batch.FlakyCandidates = 1, []domain.CheckRunID{41}, []domain.CheckName{"check"}
		f.going(40)
	},
	"a retry GitHub did not start is asked for again": func(f *fixture) {
		f.settings.FailedCheckRetries = 2
		f.queued(1)
		batch := f.batch(&failedOnActions, 1)
		batch.Retries, batch.RetriedChecks, batch.FlakyCandidates = 1, []domain.CheckRunID{41}, []domain.CheckName{"check"}
	},
	"a retry GitHub did not start, past the retries, lets the failure stand": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1)
		batch := f.batch(&failedOnActions, 1)
		batch.Retries, batch.RetriedChecks, batch.FlakyCandidates = 1, []domain.CheckRunID{41}, []domain.CheckName{"check"}
	},
	"a failed check waits for its workflow run to complete to be retried": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1)
		f.batch(&failedOnActions, 1)
		f.going(40)
	},
	"a failure past its retries stands while its workflow run is going": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1)
		batch := f.batch(&failedOnActions, 1)
		batch.Retries, batch.RetriedChecks, batch.FlakyCandidates = 1, []domain.CheckRunID{31}, []domain.CheckName{"check"}
		f.going(40)
	},
	"failed checks in several workflow runs wait for all of them to be retried at once": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.requiring("lint", "test")
		f.queued(1)
		verdict := endedOnActions(domain.CheckFailed, onActions{"lint", 40, 41}, onActions{"test", 42, 43})
		f.batch(&verdict, 1)
		f.going(42)
	},
	"a check failing again after its retry is retried with the retries left": func(f *fixture) {
		f.settings.FailedCheckRetries = 2
		f.queued(1)
		failedAgain := endedOnActions(domain.CheckFailed, onActions{"check", 40, 51})
		batch := f.batch(&failedAgain, 1)
		batch.Retries, batch.RetriedChecks, batch.FlakyCandidates = 1, []domain.CheckRunID{41}, []domain.CheckName{"check"}
	},
	"two failed checks in one workflow run are retried once": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.requiring("lint", "test")
		f.queued(1)
		verdict := endedOnActions(domain.CheckFailed, onActions{"lint", 40, 41}, onActions{"test", 40, 42})
		f.batch(&verdict, 1)
	},
	"a failure the queue cannot rerun is not retried": func(f *fixture) {
		f.settings.FailedCheckRetries = 2
		f.queued(1, 2)
		f.batch(&failed, 1, 2)
	},
	"a retried batch that passes lands and records the flake": func(f *fixture) {
		f.settings.FailedCheckRetries = 1
		f.queued(1)
		batch := f.batch(&passed, 1)
		batch.Retries, batch.FlakyCandidates = 1, []domain.CheckName{"check"}
	},
	"a failed batch behind the first is bisected without waiting": func(f *fixture) {
		f.queued(1, 2, 3, 4)
		f.batch(&pending, 1)
		f.batch(&failed, 2, 3)
		f.batch(&pending, 4)
		f.snapshot.Capacity = 1
	},
	"a failed single entry behind the first waits to be first": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&pending, 1)
		f.batch(&failed, 2)
	},

	// Two check stages.
	"the second stage starts once the first passed": func(f *fixture) {
		f.settings.SecondStageChecks = []domain.CheckName{"e2e"}
		f.settings.SecondStageWorkflows = []string{"e2e.yml"}
		f.queued(1, 2)
		waitingForE2E := domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"e2e"}}
		f.batch(&waitingForE2E, 1)
		f.batch(&pending, 2)
	},
	"the second stage starts once per batch": func(f *fixture) {
		f.settings.SecondStageChecks = []domain.CheckName{"e2e"}
		f.settings.SecondStageWorkflows = []string{"e2e.yml"}
		f.queued(1)
		waitingForE2E := domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"e2e"}}
		f.batch(&waitingForE2E, 1).SecondStage = true
	},

	// Freezes.
	"a frozen queue tests but does not land": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&passed, 1)
		f.snapshot.Freezes = []domain.Freeze{{Issue: 9, Title: "Release 2.0 in progress"}}
	},
	"a frozen queue still starts second stages and fails fast": func(f *fixture) {
		f.settings.SecondStageChecks = []domain.CheckName{"e2e"}
		f.settings.SecondStageWorkflows = []string{"e2e.yml"}
		f.queued(1, 2, 3, 4)
		f.batch(&passed, 1)
		waitingForE2E := domain.Verdict{Outcome: domain.Pending, Pending: []domain.CheckName{"e2e"}}
		f.batch(&waitingForE2E, 2)
		f.batch(&failed, 3, 4)
		f.snapshot.Freezes = []domain.Freeze{{Issue: 9, Title: "Release 2.0 in progress"}}
	},
	"a freeze already seen is not announced again": func(f *fixture) {
		f.queued(1)
		f.state.Frozen = []domain.IssueNumber{9}
		f.snapshot.Freezes = []domain.Freeze{{Issue: 9, Title: "Release 2.0 in progress"}}
	},
	"a second freeze is announced": func(f *fixture) {
		f.queued(1)
		f.state.Frozen = []domain.IssueNumber{9}
		f.snapshot.Freezes = []domain.Freeze{
			{Issue: 9, Title: "Release 2.0 in progress"}, {Issue: 12, Title: "Incident: checkout is down"},
		}
	},
	"one of two freezes ending announces nothing": func(f *fixture) {
		f.queued(1)
		f.batch(&passed, 1)
		f.state.Frozen = []domain.IssueNumber{9, 12}
		f.snapshot.Freezes = []domain.Freeze{{Issue: 12, Title: "Incident: checkout is down"}}
	},
	"the last freeze ending unfreezes the queue": func(f *fixture) {
		f.queued(1)
		f.state.Frozen = []domain.IssueNumber{9}
	},

	// Optimistic landing and pending-failure depth.
	"a batch still testing lands through a later batch that passed": func(f *fixture) {
		f.settings.OptimisticLanding = true
		f.queued(1, 2, 3)
		f.batch(&pending, 1)
		f.batch(&pending, 2)
		f.batch(&passed, 3)
	},
	"without optimistic landing a passed later batch waits for the first": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&pending, 1)
		f.batch(&passed, 2)
	},
	"a failed batch waits for the batches within the pending-failure depth": func(f *fixture) {
		f.settings.PendingFailureDepth = 2
		f.queued(1, 2, 3)
		f.batch(&failed, 1)
		f.batch(&failed, 2)
		f.batch(&pending, 3)
	},
	"a failed batch lands through a batch within the depth that passed and records a flake": func(f *fixture) {
		f.settings.PendingFailureDepth = 2
		f.queued(1, 2, 3)
		f.batch(&failed, 1)
		f.batch(&failed, 2)
		f.batch(&passed, 3)
	},
	"a batch that retried one check and failed on another records both as flaky when it lands through": func(f *fixture) {
		f.settings.PendingFailureDepth = 1
		f.requiring("a", "check")
		f.queued(1, 2)
		batch := f.batch(&failed, 1)
		batch.Retries, batch.FlakyCandidates = 1, []domain.CheckName{"a"}
		f.batch(&passed, 2)
	},
	"a cancelled batch behind the first waits to be first": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&pending, 1)
		cancelled := cancelledBy("https://github.com/o/r/actions/runs/50/job/51")
		f.batch(&cancelled, 2)
	},
	"a cancelled batch within the depth does not hold up a failed one": func(f *fixture) {
		f.settings.PendingFailureDepth = 1
		f.queued(1, 2)
		f.batch(&failed, 1)
		cancelled := cancelledBy("https://github.com/o/r/actions/runs/50/job/51")
		f.batch(&cancelled, 2)
	},
	"a failed batch is bisected when the batches within the depth failed too": func(f *fixture) {
		f.settings.PendingFailureDepth = 1
		f.queued(1, 2, 3, 4)
		f.batch(&failed, 1, 2)
		f.batch(&failed, 3)
		f.batch(&passed, 4)
	},

	// Lanes.
	"a batch takes only its lane's entries": func(f *fixture) {
		f.settings.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
		f.queued(1, 2, 3, 4)
		f.snapshot.PullRequests[1].ChangedFiles = []string{"web/app.ts"}
		f.snapshot.PullRequests[2].ChangedFiles = []string{"api/main.go"}
		f.snapshot.PullRequests[3].ChangedFiles = []string{"web/index.html"}
		f.snapshot.PullRequests[4].ChangedFiles = []string{"README.md"}
		f.snapshot.Capacity = 4
	},
	"a pull request in two lanes batches only with others in both": func(f *fixture) {
		f.settings.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
		f.queued(1, 2, 3)
		f.snapshot.PullRequests[1].ChangedFiles = []string{"web/app.ts", "api/main.go"}
		f.snapshot.PullRequests[2].ChangedFiles = []string{"web/app.ts"}
		f.snapshot.PullRequests[3].ChangedFiles = []string{"api/main.go", "web/x.ts"}
		f.snapshot.Capacity = 3
	},
	"a lane command decides the lane": func(f *fixture) {
		f.settings.LaneCommand = "scripts/lanes"
		f.queued(1, 2)
		f.snapshot.PullRequests[1].CommandLanes = []string{"backend"}
		f.snapshot.PullRequests[2].CommandLanes = []string{"frontend"}
		f.snapshot.Capacity = 2
	},
	"a lane held for more entries does not hold another": func(f *fixture) {
		f.settings.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
		f.settings.BatchWait = 15 * time.Minute
		f.queued(1, 2)
		f.snapshot.PullRequests[1].ChangedFiles = []string{"web/app.ts"}
		f.snapshot.PullRequests[2].ChangedFiles = []string{"api/main.go"}
		// #1 (web) is served first and held; #2 (api) waited long enough.
		f.settings.PriorityLevels = map[string]int{"high": 1}
		f.settings.PriorityLabelPrefix = "priority:"
		f.snapshot.PullRequests[1].Labels = append(f.snapshot.PullRequests[1].Labels, "priority:high")
		f.state.Entries[2].QueuedAt = "2025-12-31T23:00:00+00:00"
		f.snapshot.Capacity = 2
	},
	"a stacked entry in another lane waits for the one below": func(f *fixture) {
		f.settings.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2, 3)
		f.snapshot.PullRequests[1].ChangedFiles = []string{"api/main.go"}
		f.snapshot.PullRequests[2].ChangedFiles = []string{"web/app.ts"}
		f.snapshot.PullRequests[3].ChangedFiles = []string{"web/index.html"}
		f.settings.MaxBatchSize = 1
		f.snapshot.Capacity = 1
	},
	"a stacked entry waits while the lane below is held": func(f *fixture) {
		f.settings.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
		f.settings.BatchWait = 15 * time.Minute
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2, 3)
		f.snapshot.PullRequests[1].ChangedFiles = []string{"api/main.go"}
		f.snapshot.PullRequests[2].ChangedFiles = []string{"web/app.ts"}
		f.snapshot.PullRequests[3].ChangedFiles = []string{"web/index.html"}
		// #1 (api) is served first and held; #3 (web) waited long enough.
		f.settings.PriorityLevels = map[string]int{"high": 1}
		f.settings.PriorityLabelPrefix = "priority:"
		f.snapshot.PullRequests[1].Labels = append(f.snapshot.PullRequests[1].Labels, "priority:high")
		f.state.Entries[3].QueuedAt = "2025-12-31T23:00:00+00:00"
		f.snapshot.Capacity = 2
	},
	"a stacked hotfix waits while the lane below is held": func(f *fixture) {
		f.settings.LanePaths = map[string][]string{"web": {"web/**"}, "api": {"api/**"}}
		f.settings.BatchWait = 15 * time.Minute
		f.pullRequest(2, func(p *domain.PullRequest) {
			p.BaseBranch = "branch-1"
			p.Labels = []domain.LabelName{"ready-to-merge:hotfix"}
		})
		f.queued(1, 2)
		f.snapshot.PullRequests[1].ChangedFiles = []string{"api/main.go"}
		f.snapshot.PullRequests[2].ChangedFiles = []string{"web/app.ts"}
		f.snapshot.Capacity = 2
	},

	// Batching.
	"an entry with the isolate label is tested alone and no batch reaches past it": func(f *fixture) {
		f.settings.IsolateLabel = "merge-queue:isolate"
		f.queued(1, 2, 3)
		f.snapshot.PullRequests[2].Labels = append(f.snapshot.PullRequests[2].Labels, "merge-queue:isolate")
		f.snapshot.Capacity = 3
	},
	"an entry changing an isolated path is tested alone": func(f *fixture) {
		f.settings.IsolatePaths = []string{"db/migrations/**"}
		f.queued(1, 2)
		f.snapshot.PullRequests[1].ChangedFiles = []string{"README.md", "db/migrations/2026/001.sql"}
	},
	"a batch that could grow waits out the batch wait": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.queued(1, 2)
	},
	"a batch forms once its oldest entry has waited the batch wait": func(f *fixture) {
		f.settings.BatchWait = 10 * time.Minute
		f.queued(1, 2)
	},
	"a batch is held until its oldest entry, not its first, has waited": func(f *fixture) {
		// #2 is served first, by its priority, and was queued after #1.
		f.settings.BatchWait = 15 * time.Minute
		f.settings.PriorityLevels = map[string]int{"high": 1}
		f.settings.PriorityLabelPrefix = "priority:"
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = append(f.snapshot.PullRequests[2].Labels, "priority:high")
	},
	"a full batch does not wait": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.settings.MaxBatchSize = 2
		f.queued(1, 2, 3)
	},
	"an isolated entry does not wait": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.settings.IsolateLabel = "merge-queue:isolate"
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = append(f.snapshot.PullRequests[2].Labels, "merge-queue:isolate")
		f.snapshot.Capacity = 3
	},
	"the single formation does not wait": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.settings.Formation = "single"
		f.queued(1)
	},
	"an entry bisected to a batch of one does not wait": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.queued(1)
		one := 1
		f.state.Entries[1].SizeLimit = &one
	},
	"a hotfix does not wait": func(f *fixture) {
		f.settings.BatchWait = 15 * time.Minute
		f.queued(1)
		f.snapshot.PullRequests[1].Labels = []domain.LabelName{"ready-to-merge:hotfix"}
	},
	"a failed batch halves the adaptive size": func(f *fixture) {
		f.settings.AdaptiveBatchSize = true
		f.queued(1, 2, 3, 4)
		f.batch(&failed, 1, 2, 3, 4)
	},
	"the adaptive size bounds the next batch and grows after a landing": func(f *fixture) {
		f.settings.AdaptiveBatchSize = true
		two := 2
		f.state.AdaptiveSize = &two
		f.queued(1, 2, 3, 4, 5)
		f.batch(&passed, 1, 2)
	},
	"the adaptive size is dropped once it reaches max_batch_size": func(f *fixture) {
		f.settings.AdaptiveBatchSize = true
		f.settings.MaxBatchSize = 3
		two := 2
		f.state.AdaptiveSize = &two
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
	},
	"a batch formed after a landing builds on what landed": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&passed, 1)
	},
	"a refused landing keeps the batch": func(f *fixture) {
		f.queued(1)
		f.batch(&passed, 1)
		f.landings = []bool{false}
	},
	"a pending batch waits": func(f *fixture) {
		f.queued(1)
		f.batch(&pending, 1)
	},
	"a speculative batch lands right after the batch before it": func(f *fixture) {
		f.snapshot.Capacity = 2
		f.queued(1, 2)
		f.batch(&passed, 1)
		f.batch(&passed, 2)
	},
	"a failed speculative batch waits for the batch before it": func(f *fixture) {
		f.snapshot.Capacity = 2
		f.queued(1, 2)
		f.batch(&pending, 1)
		f.batch(&failed, 2)
	},
	"the base moving outside the queue abandons the chain": func(f *fixture) {
		f.queued(1)
		f.batch(&passed, 1)
		f.snapshot.BaseHead = "elsewhere"
	},
	"another base moving outside the queue is named": func(f *fixture) {
		f.settings.Base = "develop"
		f.pullRequest(1, func(p *domain.PullRequest) { p.BaseBranch = "develop" })
		f.queued(1)
		f.batch(&passed, 1)
		f.snapshot.BaseHead = "elsewhere"
	},
	"a landing the last reconcile made but did not record is completed": func(f *fixture) {
		f.queued(1)
		f.batch(&passed, 1)
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	// The reconcile that landed batch 1 took #1's label off and closed it,
	// and stopped before retargeting #2, which is stacked on it and waits
	// for a batch: #1 is told it landed, not that it was withdrawn, and #2
	// stays queued and is retargeted.
	"a landing that stopped after unlabelling and closing its pull request is completed, not withdrawn": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2)
		f.batch(&passed, 1)
		f.snapshot.PullRequests[1].Labels = nil
		f.snapshot.PullRequests[1].State = domain.PullRequestClosed
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	// #2 was labelled after the reconcile that landed #1 read what it read,
	// and #1 is still open: #2 is queued behind the landed head, so that
	// under the squash landing only its own change is applied.
	"a pull request newly labelled on top of a landing the state does not record is queued on the landed head": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1)
		f.batch(&passed, 1)
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	// Under the merge landing GitHub marks #1 merged the moment the base
	// holds its head, before the reconcile that moved it writes anything.
	"a landing by merge that stopped before writing anything is completed, not withdrawn as closed": func(f *fixture) {
		f.settings.LandingStyle = domain.MergeLanding
		f.queued(1)
		f.batch(&passed, 1)
		f.snapshot.PullRequests[1].State = domain.PullRequestMerged
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	"a landing through a later batch the last reconcile made is completed for every batch": func(f *fixture) {
		f.queued(1, 2, 3)
		f.batch(&pending, 1)
		f.batch(&failed, 2)
		f.batch(&passed, 3)
		f.snapshot.BaseHead = "b3"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true, 2: true, 3: true}
	},
	// The reconcile that landed batch 1 closed #1 and stopped before it got
	// to #2 or wrote the state.
	"a landing the last reconcile made and closed a pull request for is completed, not withdrawn": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
		f.pullRequest(1, func(p *domain.PullRequest) { p.State, p.Labels = domain.PullRequestClosed, nil })
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	"under the merge landing an unrecorded landing is completed for the pull requests GitHub marked merged": func(f *fixture) {
		f.settings.LandingStyle = domain.MergeLanding
		f.queued(1, 2)
		f.batch(&passed, 1, 2)
		f.pullRequest(1, func(p *domain.PullRequest) { p.State = domain.PullRequestMerged })
		f.pullRequest(2, func(p *domain.PullRequest) { p.State = domain.PullRequestMerged })
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	"an unrecorded landing retargets the entry stacked on it and keeps it queued": func(f *fixture) {
		f.pullRequest(2, func(p *domain.PullRequest) { p.BaseBranch = "branch-1" })
		f.queued(1, 2)
		f.batch(&passed, 1)
		f.batch(&pending, 2)
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	"an unrecorded landing keeps the head branch pushed to since": func(f *fixture) {
		f.queued(1)
		f.batch(&passed, 1)
		f.pullRequest(1, func(p *domain.PullRequest) { p.Head = "pushed" })
		f.snapshot.BaseHead = "b1"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	"an unrecorded landing the base has moved past is completed and the batch built on it abandoned": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&passed, 1)
		f.batch(&passed, 2)
		f.snapshot.BaseHead = "elsewhere"
		f.snapshot.LandedBatches = map[domain.BatchID]bool{1: true}
	},
	"a landing with no workflows to dispatch dispatches none": func(f *fixture) {
		f.settings.LandingStartsWorkflows = true
		f.queued(1)
		f.batch(&passed, 1)
	},
	"a landed pull request from a fork keeps its head branch": func(f *fixture) {
		f.queued(1)
		f.snapshot.PullRequests[1].HeadRepository = "someone/fork"
		f.batch(&passed, 1)
	},
	// Bisection.
	"a failed batch is retested in halves": func(f *fixture) {
		f.queued(1, 2, 3, 4, 5)
		f.batch(&failed, 1, 2, 3, 4, 5)
	},
	"a failed batch of one evicts its entry": func(f *fixture) {
		f.queued(1)
		f.batch(&failed, 1)
	},
	// Attempts.
	"a cancelled check from Actions starts a new attempt": func(f *fixture) {
		f.queued(1)
		verdict := cancelledBy("https://github.com/o/r/actions/runs/40/job/41")
		f.batch(&verdict, 1)
	},
	"a cancelled check from outside Actions abandons the batch": func(f *fixture) {
		f.queued(1)
		verdict := cancelledBy("https://ci.example.com/builds/9")
		f.batch(&verdict, 1)
	},
	"a batch cancelled past its reruns is abandoned": func(f *fixture) {
		f.queued(1)
		verdict := cancelledBy("https://github.com/o/r/actions/runs/40/job/41")
		batch := f.batch(&verdict, 1)
		batch.RerunChecks, batch.Reruns = []domain.CheckRunID{1, 2, 3}, 3
	},
	"cancelled checks in several workflows start one attempt": func(f *fixture) {
		f.requiring("a", "b", "c", "d")
		f.queued(1)
		verdict := endedOnActions(domain.CheckCancelled,
			onActions{"a", 40, 41}, onActions{"b", 42, 43}, onActions{"c", 44, 45}, onActions{"d", 46, 47})
		f.batch(&verdict, 1)
	},
	"two cancelled checks in one workflow run are rerun once": func(f *fixture) {
		f.requiring("lint", "test")
		f.queued(1)
		verdict := endedOnActions(domain.CheckCancelled, onActions{"lint", 40, 41}, onActions{"test", 40, 42})
		f.batch(&verdict, 1)
	},
	"cancelled checks already rerun wait for their rerun": func(f *fixture) {
		f.requiring("lint", "test")
		f.queued(1)
		verdict := endedOnActions(domain.CheckCancelled, onActions{"lint", 40, 41}, onActions{"test", 40, 42})
		batch := f.batch(&verdict, 1)
		batch.RerunChecks, batch.Reruns = []domain.CheckRunID{41, 42}, 1
		f.going(40)
	},
	"cancelled checks whose rerun GitHub did not start are rerun again": func(f *fixture) {
		f.requiring("lint", "test")
		f.queued(1)
		verdict := endedOnActions(domain.CheckCancelled, onActions{"lint", 40, 41}, onActions{"test", 40, 42})
		batch := f.batch(&verdict, 1)
		batch.RerunChecks, batch.Reruns = []domain.CheckRunID{41, 42}, 1
	},
	"a cancelled check waits for its workflow run to complete to be rerun": func(f *fixture) {
		f.requiring("lint", "test")
		f.queued(1)
		verdict := endedOnActions(domain.CheckCancelled, onActions{"lint", 40, 41}, onActions{"test", 40, 42})
		f.batch(&verdict, 1)
		f.going(40)
	},
	"a batch cancelled again after a rerun starts its next attempt": func(f *fixture) {
		f.requiring("a", "b", "c")
		f.queued(1)
		verdict := endedOnActions(domain.CheckCancelled, onActions{"a", 40, 51}, onActions{"b", 42, 52}, onActions{"c", 44, 53})
		batch := f.batch(&verdict, 1)
		batch.RerunChecks, batch.Reruns = []domain.CheckRunID{41, 43, 45}, 1
	},
	// Formation.
	"capacity bounds the batches testing": func(f *fixture) {
		f.queued(1, 2)
		f.batch(&pending, 1)
	},
	"max batch size bounds a batch": func(f *fixture) {
		f.settings.MaxBatchSize = 2
		f.snapshot.Capacity = 2
		f.queued(1, 2, 3)
	},
	"the single formation tests one entry at a time": func(f *fixture) {
		f.settings.Formation = "single"
		f.snapshot.Capacity = 2
		f.queued(1, 2)
	},
	"candidates git leaves out are evicted and the rest form the batch": func(f *fixture) {
		f.queued(1, 2, 3)
		f.leftOut[2] = domain.LeftOut{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch in a.py"}
	},
	"a build that applies nothing forms no batch": func(f *fixture) {
		f.queued(1)
		f.leftOut[1] = domain.LeftOut{Reason: domain.EvictedNoChanges}
	},
	"a build that fails stops formation and keeps its entries queued": func(f *fixture) {
		f.snapshot.Capacity = 2
		f.queued(1)
		f.buildFails = true
	},
	"the hotfix goes first in the next batch": func(f *fixture) {
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = []domain.LabelName{"ready-to-merge:hotfix"}
		f.state.Entries[2].Priority = domain.UrgentPriority
		f.state.Entries[1].SizeLimit = limit(1)
		f.state.Entries[2].SizeLimit = limit(1)
	},
	"a waiting hotfix does not preempt by default": func(f *fixture) {
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = []domain.LabelName{"ready-to-merge:hotfix"}
		f.batch(&pending, 1)
	},
	"a waiting hotfix preempts when configured": func(f *fixture) {
		f.settings.HotfixPreempts = true
		f.queued(1, 2)
		f.snapshot.PullRequests[2].Labels = []domain.LabelName{"ready-to-merge:hotfix"}
		f.batch(&pending, 1)
	},
	// Reporting.
	"missing labels are created first": func(f *fixture) {
		f.snapshot.MissingLabels = []domain.LabelName{"ready-to-merge", "ready-to-merge:hotfix"}
	},
	"auto-merge is turned off on a queued pull request": func(f *fixture) {
		f.pullRequest(1, func(p *domain.PullRequest) { p.AutoMerge, p.NodeID = true, "PR_1" })
	},
	"an orphan batch branch is deleted": func(f *fixture) {
		f.snapshot.BatchBranches = []domain.BranchName{"merge-queue/batch-9"}
	},
	"a batch without its pull request gets one": func(f *fixture) {
		f.queued(1)
		batch := f.batch(&pending, 1)
		f.snapshot.OpenBatchPullRequests[batch.Branch] = false
	},
	"positions number batched entries first, then the queue": func(f *fixture) {
		f.queued(1, 2, 3)
		f.snapshot.PullRequests[3].OwnVerdict = pending
		f.batch(&pending, 1)
	},
}

func TestPlans(t *testing.T) {
	t.Parallel()
	for name, setUp := range scenarios {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			setUp(f)
			_, got := f.plan()
			golden(t, fileName(name), got)
		})
	}
}

// A status comment whose text is unchanged is not rewritten.
func TestAnUnchangedStatusCommentIsNotRewritten(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.queued(1)
	f.batch(&pending, 1)
	plan, _ := f.plan()
	second := newFixture(t)
	second.state = plan.State
	second.snapshot.PullRequests = f.snapshot.PullRequests
	second.snapshot.BatchVerdicts = map[domain.BatchID]domain.Verdict{1: pending}
	second.snapshot.OpenBatchPullRequests = map[domain.BranchName]bool{"merge-queue/batch-1": true}
	second.snapshot.BatchBranches = []domain.BranchName{"merge-queue/batch-1"}
	again, got := second.plan()
	if len(again.Actions) != 0 {
		t.Fatalf("a reconcile with nothing new acted:\n%s", got)
	}
}

// A batch built behind one still testing is built on that batch's candidate
// commit, and is told the base head too: git needs both to say whether an
// entry conflicts with the base branch or with the batch ahead.
func TestASpeculativeBuildNamesTheBaseHeadBesideItsBatchBase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.snapshot.Capacity = 2
	ahead := f.batch(&pending, 1)
	f.queued(2)
	plan, got := f.plan()
	for _, action := range plan.Actions {
		if build, ok := action.(domain.BuildBatch); ok {
			if build.BatchBase != ahead.Candidate || build.BaseHead != f.snapshot.BaseHead || build.BaseHead == build.BatchBase {
				t.Fatalf("built on %s with base head %s", build.BatchBase, build.BaseHead)
			}
			return
		}
	}
	t.Fatalf("no batch was built:\n%s", got)
}

// #3 breaks the build. Each reconcile halves the batch it is in until it
// fails alone and is evicted; everything else lands.
func TestBisectionNarrowsToTheEntryThatFailsAlone(t *testing.T) {
	t.Parallel()
	setUp := newFixture(t)
	setUp.queued(1, 2, 3, 4, 5, 6, 7, 8)
	state, pullRequests := setUp.state, setUp.snapshot.PullRequests
	baseHead := domain.CommitSHA("base")
	verdicts := map[domain.BatchID]domain.Verdict{}
	var departed []domain.EntryDeparted
	var landed []domain.PullRequestNumber
	for round := 0; round < 20 && (len(state.Entries) > 0 || len(state.Batches) > 0); round++ {
		f := newFixture(t)
		f.state, f.snapshot.PullRequests, f.snapshot.BaseHead = state, pullRequests, baseHead
		for _, batch := range state.Batches {
			f.snapshot.BatchVerdicts[batch.ID] = verdicts[batch.ID]
			f.snapshot.OpenBatchPullRequests[batch.Branch] = true
		}
		plan, _ := f.plan()
		for _, event := range plan.Events {
			switch e := event.(type) {
			case domain.EntryDeparted:
				departed = append(departed, e)
			case domain.BatchLanded:
				landed = append(landed, e.Batch.Entries...)
				baseHead = e.Batch.Candidate
			case domain.BatchFormed:
				verdicts[e.Batch.ID] = passed
				if e.Batch.Holds(3) {
					verdicts[e.Batch.ID] = failed
				}
			}
		}
		// What the executor would do to the pull requests.
		for _, action := range plan.Actions {
			switch act := action.(type) {
			case domain.RemoveLabels:
				pullRequests[act.Entry].Labels = nil
			case domain.ClosePullRequest:
				pullRequests[act.Entry].State = domain.PullRequestClosed
			}
		}
		state = plan.State
	}
	if len(departed) != 1 || departed[0].Entry != 3 || departed[0].Reason != domain.EvictedFailedAlone ||
		!strings.Contains(departed[0].Detail, "https://ci.example/check/41") {
		t.Fatalf("departed = %+v", departed)
	}
	slices.Sort(landed)
	if !slices.Equal(landed, []domain.PullRequestNumber{1, 2, 4, 5, 6, 7, 8}) || len(state.Entries) != 0 {
		t.Fatalf("landed = %v, left = %v", landed, state.QueuedEntries())
	}
}
