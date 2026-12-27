package domain_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Like the boundary scenarios in plan_boundary_test.go, each test here pins
// a comparison or a condition that could be flipped or dropped without any
// other test in the package failing.

// repeats is how many times a result that depends on Go's random map
// iteration order is asked for: a result right only by the luck of one
// order is wrong in at least one of them.
const repeats = 32

func TestTheNewestCheckIsTheLatestReportedThenTheHighestID(t *testing.T) {
	t.Parallel()
	at := func(state domain.CheckState, time string, id int64) domain.Check {
		reported := check("check", state, 15368, id)
		reported.Reported.Time = time
		return reported
	}
	scan := check("scan", domain.CheckPassed, 0, 1)
	// The rerun completed later, though GitHub gave the first run's check a
	// higher id.
	verdict := judge(t, at(domain.CheckFailed, "2026-01-01T00:00:01Z", 9), at(domain.CheckPassed, "2026-01-01T00:00:02Z", 1), scan)
	if verdict.Outcome != domain.Passed {
		t.Errorf("the check reported later did not decide: %+v", verdict)
	}
	verdict = judge(t, at(domain.CheckPassed, "2026-01-01T00:00:01Z", 2), at(domain.CheckFailed, "2026-01-01T00:00:01Z", 1), scan)
	if verdict.Outcome != domain.Passed {
		t.Errorf("of two checks reported at once, the higher id did not decide: %+v", verdict)
	}
}

func TestAFailedRequirementDecidesWhileOthersAreStillPending(t *testing.T) {
	t.Parallel()
	verdict := judge(t, check("check", domain.CheckFailed, 15368, 1))
	if verdict.Outcome != domain.Failed || !slices.Equal(verdict.Failed, []domain.CheckName{"check"}) ||
		!slices.Equal(verdict.Pending, []domain.CheckName{"scan"}) {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestARequirementBoundToNoAppCountsACheckFromAnyApp(t *testing.T) {
	t.Parallel()
	verdict := judge(t, check("check", domain.CheckPassed, 15368, 1), check("scan", domain.CheckPassed, 999, 1))
	if verdict.Outcome != domain.Passed {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestAFailureIsDescribedOnlyWhenThereIsOneAndLinkedOnlyWhenItHasALink(t *testing.T) {
	t.Parallel()
	if got := judge(t, check("check", domain.CheckPassed, 15368, 1)).DescribeFailure(); got != "" {
		t.Errorf("a verdict with no failure describes one: %q", got)
	}
	unlinked := check("check", domain.CheckFailed, 15368, 1)
	unlinked.Link = ""
	if got := judge(t, unlinked).DescribeFailure(); got != "failed: check" {
		t.Errorf("a failure without a link is described as %q", got)
	}
}

func TestTheFirstLinkIsTheAlphabeticallyFirstWhateverTheOrderRead(t *testing.T) {
	t.Parallel()
	verdict := domain.Verdict{Newest: map[domain.CheckName]domain.Check{}}
	for _, name := range []domain.CheckName{"h", "g", "f", "e", "d", "c", "b", "a"} {
		verdict.Newest[name] = domain.Check{Name: name, Link: "https://ci/" + string(name)}
	}
	for range repeats {
		if link := verdict.FirstLink(); link != "https://ci/a" {
			t.Fatalf("first link = %q", link)
		}
	}
}

func TestAWorkflowRunIsReadOnlyFromAWholeRunNumber(t *testing.T) {
	t.Parallel()
	for _, link := range []string{
		"https://github.com/o/r/actions/runs/12x", "https://github.com/o/r/actions/runs/12-3/job/4",
	} {
		if got := domain.WorkflowRunOf(domain.Check{Link: link}); got != 0 {
			t.Errorf("WorkflowRunOf(%q) = %d", link, got)
		}
	}
}

// A new attempt reruns the workflow runs of the failed and of the cancelled
// checks, each once however many of its jobs are required, and none for a
// check that did not run on Actions.
func TestTheWorkflowRunsToRerunAreTheFailedAndCancelledChecksEachOnce(t *testing.T) {
	t.Parallel()
	on := func(link string) domain.Check { return domain.Check{Link: link} }
	verdict := domain.Verdict{
		Failed: []domain.CheckName{"lint", "test", "external"}, Cancelled: []domain.CheckName{"e2e"},
		Newest: map[domain.CheckName]domain.Check{
			"lint":     on("https://github.com/o/r/actions/runs/40/job/1"),
			"test":     on("https://github.com/o/r/actions/runs/40/job/2"),
			"external": on("https://ci.example.com/builds/9"),
			"e2e":      on("https://github.com/o/r/actions/runs/41/job/3"),
			"passed":   on("https://github.com/o/r/actions/runs/42/job/4"),
		},
	}
	if runs := verdict.WorkflowRunsToRerun(); !slices.Equal(runs, []domain.WorkflowRunID{40, 41}) {
		t.Fatalf("runs = %v", runs)
	}
}

func TestEitherClassicEndpointAnsweringSkipsTheOther(t *testing.T) {
	t.Parallel()
	answered := []domain.RequirementReading{reading(domain.SourceBranch, true)}
	if !domain.SkipsSource(domain.SourceProtection, answered) {
		t.Error("protection is read although the branch endpoint answered")
	}
	if domain.SkipsSource(domain.SourceRulesets, answered) {
		t.Error("rulesets are skipped: they add to classic protection, whichever endpoint answered")
	}
}

func TestAnUnreadableSourceAddsNoRequirementAndTheResultIsSorted(t *testing.T) {
	t.Parallel()
	names := []domain.CheckName{"h", "g", "f", "e", "d", "c", "b", "a"}
	var reported []domain.CheckRequirement
	for _, name := range names {
		reported = append(reported, domain.CheckRequirement{Name: name})
	}
	readings := []domain.RequirementReading{
		reading(domain.SourceProtection, false, domain.CheckRequirement{Name: "stale"}),
		reading(domain.SourceRulesets, true, reported...),
	}
	slices.Sort(names)
	for range repeats {
		found, err := domain.CombineRequirements(readings, nil)
		if err != nil || !slices.Equal(domain.RequirementNames(found), names) {
			t.Fatalf("found = %v, err = %v", found, err)
		}
	}
}

// A requirement bound to an app stays bound whichever source is read first:
// the unbound one of the same name would let any app's check satisfy it.
func TestAnAppBoundRequirementIsKeptOverAnUnboundOneReadAfterIt(t *testing.T) {
	t.Parallel()
	readings := []domain.RequirementReading{
		reading(domain.SourceBranch, true, domain.CheckRequirement{Name: "check", App: 15368}),
		reading(domain.SourceRulesets, true, domain.CheckRequirement{Name: "check"}),
	}
	found, err := domain.CombineRequirements(readings, nil)
	if err != nil || !slices.Equal(found, []domain.CheckRequirement{{Name: "check", App: 15368}}) {
		t.Fatalf("found = %v, err = %v", found, err)
	}
}

func TestOfSeveralPriorityLabelsTheHighestLevelCounts(t *testing.T) {
	t.Parallel()
	settings := domain.Settings{
		HotfixLabel: "ready-to-merge:hotfix", PriorityLabelPrefix: "priority:",
		PriorityLevels: map[string]int{"lowest": -9, "low": -1, "mid": 5, "high": 9},
	}
	labelled := func(labels ...domain.LabelName) *domain.PullRequest { return &domain.PullRequest{Labels: labels} }
	for range repeats {
		if got := settings.PriorityOf(labelled("priority:low", "priority:high", "priority:mid")); got != 9 {
			t.Fatalf("priority = %d, want the highest level, 9", got)
		}
		if got := settings.PriorityOf(labelled("priority:low", "priority:lowest")); got != -1 {
			t.Fatalf("priority = %d, want the higher of two negative levels, -1", got)
		}
	}
	if got := settings.PriorityOf(labelled("priority:high", "ready-to-merge:hotfix")); got != domain.UrgentPriority {
		t.Fatalf("a hotfix with a priority label has priority %d", got)
	}
	want := []domain.LabelName{"priority:high", "priority:low", "priority:lowest", "priority:mid"}
	for range repeats {
		if got := settings.PriorityLabels(); !slices.Equal(got, want) {
			t.Fatalf("priority labels = %v, want them sorted", got)
		}
	}
}

// What [lanes] command printed is a set: a lane named twice, or in another
// order, is the same lane, so the pull requests still share a batch.
func TestALaneCommandsLanesAreASet(t *testing.T) {
	t.Parallel()
	settings := domain.Settings{LaneCommand: "scripts/lanes"}
	lane := settings.LaneOf(&domain.PullRequest{CommandLanes: []string{"web", "api", "web"}})
	if lane != "api+web" || lane != settings.LaneOf(&domain.PullRequest{CommandLanes: []string{"api", "web"}}) {
		t.Fatalf("lane = %q", lane)
	}
}

// A status comment is recorded with its digest, so the next reconcile does
// not rewrite it; one written for an entry that has since left is dropped.
func TestAStatusCommentIsRecordedWithItsDigestOnAnEntryStillQueued(t *testing.T) {
	t.Parallel()
	state := domain.NewState()
	state.Entries[1] = &domain.Entry{PullRequest: 1}
	state.RecordStatusComment(1, 77, "digest")
	if entry := state.Entries[1]; entry.StatusComment == nil || *entry.StatusComment != 77 || entry.StatusDigest != "digest" {
		t.Fatalf("entry = %+v", state.Entries[1])
	}
	state.RecordStatusComment(2, 78, "digest")
	if len(state.Entries) != 1 {
		t.Fatalf("recording a comment for an entry that left made one: %v", state.QueuedEntries())
	}
}

// A state file whose entries are null, or a State built without them, is
// an empty queue: it is read to a state entries can be added to, and
// written as v1 wrote one.
func TestAStateWithoutEntriesReadsAndWritesAsAnEmptyQueue(t *testing.T) {
	t.Parallel()
	decoded, err := domain.DecodeState([]byte(`{"version": 1, "next_batch": 1, "entries": null, "batches": null}`))
	if err != nil || decoded.Entries == nil {
		t.Fatalf("decoded = %+v, err = %v", decoded, err)
	}
	// An entry that is null is no entry: nothing queued is read through it.
	decoded, err = domain.DecodeState([]byte(`{"version": 1, "next_batch": 1, "entries": {"7": null}, "batches": []}`))
	if err != nil || len(decoded.QueuedEntries()) != 0 {
		t.Fatalf("decoded = %+v, err = %v", decoded, err)
	}
	encoded, err := (&domain.State{Version: domain.StateVersion, NextBatchID: 1}).Encode()
	if err != nil || !strings.Contains(string(encoded), `"batches": []`) || !strings.Contains(string(encoded), `"entries": {}`) {
		t.Fatalf("encoded = %s, err = %v", encoded, err)
	}
}

// GitHub's ids are 64-bit. Sorting the state's keys must not round one
// through a float, which holds 53 bits.
func TestAnIDPastWhatAFloatHoldsRoundTripsExactly(t *testing.T) {
	t.Parallel()
	const big = 1<<62 + 1
	comment := domain.CommentID(big)
	state := domain.NewState()
	state.Entries[1] = &domain.Entry{PullRequest: 1, StatusComment: &comment}
	state.Batches = []*domain.Batch{{ID: 1, Entries: []domain.PullRequestNumber{1}, RerunChecks: []domain.CheckRunID{big}, Reruns: 1}}
	encoded, err := state.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := domain.DecodeState(encoded)
	if err != nil || *decoded.Entries[1].StatusComment != big || decoded.Batches[0].RerunChecks[0] != big {
		t.Fatalf("err = %v, encoded = %s", err, encoded)
	}
}

func TestAPathGlobMatchesTheWholePath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pattern, name string
		match         bool
	}{
		// The pattern ends before the path does.
		{"web/*", "web/apps/site.ts", false},
		{"web", "web/app.ts", false},
		// The path ends before the pattern does, after a `**`.
		{"web/**/package.json", "web", false},
		{"**/package.json", "web", false},
		{"web/**", "web", true},
	}
	for _, c := range cases {
		if got := domain.MatchPathGlob(c.pattern, c.name); got != c.match {
			t.Errorf("MatchPathGlob(%q, %q) = %v, want %v", c.pattern, c.name, got, c.match)
		}
	}
}
