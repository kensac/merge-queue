package domain_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

var requirements = []domain.CheckRequirement{{Name: "check", App: 15368}, {Name: "scan"}}

func check(name domain.CheckName, state domain.CheckState, app, order int64) domain.Check {
	return domain.Check{
		Name: name, State: state, App: app, CheckRun: domain.CheckRunID(order),
		Link: fmt.Sprintf("https://ci/%s/%d", name, order), Reported: domain.CheckOrder{Time: "t", ID: order},
	}
}

func judge(t *testing.T, checks ...domain.Check) domain.Verdict {
	t.Helper()
	verdict, err := domain.Judge(checks, requirements)
	if err != nil {
		t.Fatal(err)
	}
	return verdict
}

func TestEveryRequirementPassingIsPassed(t *testing.T) {
	t.Parallel()
	verdict := judge(t, check("check", domain.CheckPassed, 15368, 1), check("scan", domain.CheckPassed, 0, 1))
	if verdict.Outcome != domain.Passed || verdict.Describe() != "all required checks passed" {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestAMissingCheckIsPendingNeverPassed(t *testing.T) {
	t.Parallel()
	verdict := judge(t, check("check", domain.CheckPassed, 15368, 1))
	if verdict.Outcome != domain.Pending || verdict.Describe() != "waiting on: scan" {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestTheNewestCheckOfARequirementDecides(t *testing.T) {
	t.Parallel()
	verdict := judge(t, check("check", domain.CheckFailed, 15368, 1), check("check", domain.CheckPassed, 15368, 2),
		check("scan", domain.CheckPassed, 0, 1))
	if verdict.Outcome != domain.Passed {
		t.Fatalf("a rerun that passed did not replace the failure: %+v", verdict)
	}
	verdict = judge(t, check("check", domain.CheckPassed, 15368, 2), check("check", domain.CheckFailed, 15368, 3),
		check("scan", domain.CheckPassed, 0, 1))
	if verdict.Outcome != domain.Failed || verdict.Newest["check"].Link != "https://ci/check/3" ||
		verdict.Describe() != "failed: check" || verdict.DescribeFailure() != "failed: [check](https://ci/check/3)" {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestTheFirstLinkIsTheFirstRequirementsWithOne(t *testing.T) {
	t.Parallel()
	unlinked := check("check", domain.CheckRunning, 15368, 1)
	unlinked.Link = ""
	verdict := judge(t, unlinked, check("scan", domain.CheckRunning, 0, 2))
	if link := verdict.FirstLink(); link != "https://ci/scan/2" {
		t.Fatalf("first link = %q, want the one requirement with a link", link)
	}
	verdict = judge(t, check("check", domain.CheckRunning, 15368, 1), check("scan", domain.CheckRunning, 0, 2))
	if link := verdict.FirstLink(); link != "https://ci/check/1" {
		t.Fatalf("first link = %q, want check's", link)
	}
	if link := judge(t).FirstLink(); link != "" {
		t.Fatalf("first link of no checks = %q", link)
	}
}

func TestACheckFromTheWrongAppDoesNotCount(t *testing.T) {
	t.Parallel()
	verdict := judge(t, check("check", domain.CheckPassed, 999, 1), check("scan", domain.CheckPassed, 0, 1))
	if verdict.Outcome != domain.Pending {
		t.Fatalf("outcome = %s", verdict.Outcome)
	}
}

func TestACancelledCheckIsPending(t *testing.T) {
	t.Parallel()
	verdict := judge(t, check("check", domain.CheckCancelled, 15368, 1), check("scan", domain.CheckPassed, 0, 1))
	if verdict.Outcome != domain.Pending || verdict.Describe() != "waiting on: check (cancelled)" ||
		!slices.Equal(verdict.Cancelled, []domain.CheckName{"check"}) {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestJudgingAgainstNoRequirementsIsAnError(t *testing.T) {
	t.Parallel()
	if _, err := domain.Judge(nil, nil); !errors.Is(err, domain.ErrNoCheckRequirements) {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckStates(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status, conclusion string
		want               domain.CheckState
	}{
		{"in_progress", "", domain.CheckRunning},
		{"COMPLETED", "SUCCESS", domain.CheckPassed},
		{"completed", "skipped", domain.CheckPassed},
		{"completed", "neutral", domain.CheckPassed},
		{"completed", "cancelled", domain.CheckCancelled},
		{"completed", "timed_out", domain.CheckFailed},
		{"completed", "action_required", domain.CheckFailed},
	}
	for _, tc := range cases {
		if got := domain.CheckStateOfRun(tc.status, tc.conclusion); got != tc.want {
			t.Errorf("CheckStateOfRun(%q, %q) = %s, want %s", tc.status, tc.conclusion, got, tc.want)
		}
	}
	for state, want := range map[string]domain.CheckState{
		"success": domain.CheckPassed, "pending": domain.CheckRunning, "EXPECTED": domain.CheckRunning,
		"failure": domain.CheckFailed, "error": domain.CheckFailed,
	} {
		if got := domain.CheckStateOfStatus(state); got != want {
			t.Errorf("CheckStateOfStatus(%q) = %s, want %s", state, got, want)
		}
	}
}

func TestAWorkflowRunIsReadFromAnActionsLinkOnly(t *testing.T) {
	t.Parallel()
	cases := map[string]domain.WorkflowRunID{
		"https://github.com/o/r/actions/runs/123/job/456": 123,
		"https://github.com/o/r/actions/runs/77":          77,
		"https://ci.example.com/builds/9":                 0,
		"":                                                0,
	}
	for link, want := range cases {
		if got := domain.WorkflowRunOf(domain.Check{Link: link}); got != want {
			t.Errorf("WorkflowRunOf(%q) = %d, want %d", link, got, want)
		}
	}
}

func reading(source domain.RequirementSource, readable bool, requirements ...domain.CheckRequirement) domain.RequirementReading {
	return domain.RequirementReading{Source: source, Readable: readable, Requirements: requirements}
}

func TestRequirementsUnionClassicProtectionAndRulesetsPreferringAnApp(t *testing.T) {
	t.Parallel()
	readings := []domain.RequirementReading{
		reading(domain.SourceProtection, false),
		reading(domain.SourceBranch, true, domain.CheckRequirement{Name: "check"}),
		reading(domain.SourceRulesets, true, domain.CheckRequirement{Name: "scan", App: 7},
			domain.CheckRequirement{Name: "check", App: 15368}),
	}
	found, err := domain.CombineRequirements(readings, nil)
	want := []domain.CheckRequirement{{Name: "check", App: 15368}, {Name: "scan", App: 7}}
	if err != nil || !slices.Equal(found, want) {
		t.Fatalf("found = %v, err = %v", found, err)
	}
}

func TestTheSecondClassicSourceIsSkippedOnceOneAnswered(t *testing.T) {
	t.Parallel()
	answered := []domain.RequirementReading{reading(domain.SourceProtection, true)}
	if !domain.SkipsSource(domain.SourceBranch, answered) || domain.SkipsSource(domain.SourceRulesets, answered) {
		t.Fatal("classic protection is read twice, or rulesets are skipped")
	}
	unreadable := []domain.RequirementReading{reading(domain.SourceProtection, false)}
	if domain.SkipsSource(domain.SourceBranch, unreadable) {
		t.Fatal("the branch endpoint was skipped although protection was unreadable")
	}
}

func TestTheFallbackIsUsedOnlyWhenNothingReportedAndNeverNothing(t *testing.T) {
	t.Parallel()
	unreadable := []domain.RequirementReading{reading(domain.SourceProtection, false)}
	found, err := domain.CombineRequirements(unreadable, []domain.CheckName{"check"})
	if err != nil || !slices.Equal(found, []domain.CheckRequirement{{Name: "check"}}) {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	if _, err := domain.CombineRequirements(unreadable, nil); !errors.Is(err, domain.ErrNoRequirementsFound) {
		t.Fatalf("err = %v", err)
	}
	reported := []domain.RequirementReading{reading(domain.SourceRulesets, true, domain.CheckRequirement{Name: "x"})}
	if found, _ := domain.CombineRequirements(reported, []domain.CheckName{"check"}); len(found) != 1 || found[0].Name != "x" {
		t.Fatalf("the fallback replaced what a source reported: %v", found)
	}
}
