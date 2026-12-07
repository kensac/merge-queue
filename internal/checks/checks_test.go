package checks_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/kensac/merge-queue/internal/checks"
	"github.com/kensac/merge-queue/internal/model"
)

var required = []checks.Required{{Context: "check", AppID: 15368}, {Context: "scan"}}

func run(name string, state checks.State, app int64, order int64) checks.Context {
	return checks.Context{
		Name: name, State: state, AppID: app,
		URL: fmt.Sprintf("https://ci/%s/%d", name, order), Order: checks.Order{Time: "t", ID: order},
	}
}

func evaluate(t *testing.T, contexts ...checks.Context) model.CheckReport {
	t.Helper()
	report, err := checks.Evaluate(contexts, required)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestAllRequiredChecksPassingIsSuccess(t *testing.T) {
	report := evaluate(t, run("check", checks.Passed, 15368, 1), run("scan", checks.Passed, 0, 1))
	if report.Verdict != model.Success {
		t.Fatalf("verdict = %s", report.Verdict)
	}
}

func TestAMissingRequiredCheckIsPendingNeverSuccess(t *testing.T) {
	report := evaluate(t, run("check", checks.Passed, 15368, 1))
	if report.Verdict != model.Pending || !slices.Equal(report.Pending, []string{"scan"}) {
		t.Fatalf("report = %+v", report)
	}
}

func TestTheNewestRunOfACheckDecides(t *testing.T) {
	report := evaluate(t, run("check", checks.Failed, 15368, 1), run("check", checks.Passed, 15368, 2),
		run("scan", checks.Passed, 0, 1))
	if report.Verdict != model.Success {
		t.Fatalf("a rerun that passed did not replace the failure: %+v", report)
	}
	report = evaluate(t, run("check", checks.Passed, 15368, 2), run("check", checks.Failed, 15368, 3),
		run("scan", checks.Passed, 0, 1))
	if report.Verdict != model.Failure || report.URLs["check"] != "https://ci/check/3" {
		t.Fatalf("report = %+v", report)
	}
}

func TestACheckFromTheWrongAppDoesNotCount(t *testing.T) {
	report := evaluate(t, run("check", checks.Passed, 999, 1), run("scan", checks.Passed, 0, 1))
	if report.Verdict != model.Pending {
		t.Fatalf("verdict = %s", report.Verdict)
	}
}

func TestACancelledRunIsPending(t *testing.T) {
	report := evaluate(t, run("check", checks.Cancelled, 15368, 1), run("scan", checks.Passed, 0, 1))
	if report.Verdict != model.Pending || !slices.Equal(report.Pending, []string{"check (cancelled)"}) ||
		!slices.Equal(report.Cancelled, []string{"check"}) {
		t.Fatalf("report = %+v", report)
	}
}

func TestJudgingAgainstNoRequiredChecksIsAnError(t *testing.T) {
	if _, err := checks.Evaluate(nil, nil); !errors.Is(err, checks.ErrNoRequired) {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckRunStates(t *testing.T) {
	cases := []struct {
		status, conclusion string
		want               checks.State
	}{
		{"in_progress", "", checks.Running},
		{"COMPLETED", "SUCCESS", checks.Passed},
		{"completed", "skipped", checks.Passed},
		{"completed", "neutral", checks.Passed},
		{"completed", "cancelled", checks.Cancelled},
		{"completed", "timed_out", checks.Failed},
		{"completed", "action_required", checks.Failed},
	}
	for _, tc := range cases {
		if got := checks.CheckRunState(tc.status, tc.conclusion); got != tc.want {
			t.Errorf("CheckRunState(%q, %q) = %s, want %s", tc.status, tc.conclusion, got, tc.want)
		}
	}
	for state, want := range map[string]checks.State{
		"success": checks.Passed, "pending": checks.Running, "EXPECTED": checks.Running,
		"failure": checks.Failed, "error": checks.Failed,
	} {
		if got := checks.StatusState(state); got != want {
			t.Errorf("StatusState(%q) = %s, want %s", state, got, want)
		}
	}
}

func source(result []checks.Required, readable bool, calls *[]string, name string) checks.Source {
	return func(string) ([]checks.Required, bool, error) {
		*calls = append(*calls, name)
		return result, readable, nil
	}
}

func TestDiscoveryUnionsClassicProtectionAndRulesets(t *testing.T) {
	var calls []string
	registry := map[string]checks.Source{
		"protection": source(nil, false, &calls, "protection"),
		"branch":     source([]checks.Required{{Context: "check"}}, true, &calls, "branch"),
		"rulesets": source([]checks.Required{{Context: "scan", AppID: 7}, {Context: "check", AppID: 15368}},
			true, &calls, "rulesets"),
	}
	found, err := checks.Discover("main", []string{"protection", "branch", "rulesets"}, registry, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []checks.Required{{Context: "check", AppID: 15368}, {Context: "scan", AppID: 7}}
	if !slices.Equal(found, want) || !slices.Equal(calls, []string{"protection", "branch", "rulesets"}) {
		t.Fatalf("found = %v, calls = %v", found, calls)
	}
}

func TestDiscoverySkipsTheSecondClassicEndpointOnceOneAnswered(t *testing.T) {
	var calls []string
	registry := map[string]checks.Source{
		"protection": source([]checks.Required{{Context: "check"}}, true, &calls, "protection"),
		"branch":     source(nil, true, &calls, "branch"),
	}
	found, err := checks.Discover("main", []string{"protection", "branch"}, registry, nil)
	if err != nil || !slices.Equal(found, []checks.Required{{Context: "check"}}) || len(calls) != 1 {
		t.Fatalf("found = %v, calls = %v, err = %v", found, calls, err)
	}
}

func TestDiscoveryFallsBackOnlyWhenNothingWasReadableAndNeverToNothing(t *testing.T) {
	var calls []string
	unreadable := map[string]checks.Source{"protection": source(nil, false, &calls, "protection")}
	found, err := checks.Discover("main", []string{"protection"}, unreadable, []string{"check"})
	if err != nil || !slices.Equal(found, []checks.Required{{Context: "check"}}) {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	if _, err := checks.Discover("main", []string{"protection"}, unreadable, nil); err == nil {
		t.Fatal("discovered nothing and did not say so")
	}
	if _, err := checks.Discover("main", []string{"nope"}, unreadable, nil); err == nil {
		t.Fatal("an unknown source was accepted")
	}
}

func TestDiscoveryStopsAtAnErrorReadingASource(t *testing.T) {
	broken := map[string]checks.Source{"rulesets": func(string) ([]checks.Required, bool, error) {
		return nil, false, errors.New("boom")
	}}
	if _, err := checks.Discover("main", []string{"rulesets"}, broken, []string{"check"}); err == nil {
		t.Fatal("an error reading a source fell back instead of failing")
	}
}

func TestProtectionPayloadsParseWithAndWithoutApps(t *testing.T) {
	var withApps, withoutApps checks.ProtectionChecks
	_ = json.Unmarshal([]byte(`{"contexts": ["a"], "checks": [{"context": "a", "app_id": 5}]}`), &withApps)
	_ = json.Unmarshal([]byte(`{"contexts": ["a"]}`), &withoutApps)
	if got := checks.FromProtection(withApps); !slices.Equal(got, []checks.Required{{Context: "a", AppID: 5}}) {
		t.Fatalf("with apps = %v", got)
	}
	if got := checks.FromProtection(withoutApps); !slices.Equal(got, []checks.Required{{Context: "a"}}) {
		t.Fatalf("without apps = %v", got)
	}
	var rules []checks.Rule
	_ = json.Unmarshal([]byte(`[{"type": "pull_request"}, {"type": "required_status_checks",
		"parameters": {"required_status_checks": [{"context": "b"}, {"context": "c", "integration_id": 9}]}}]`), &rules)
	if got := checks.FromRules(rules); !slices.Equal(got, []checks.Required{{Context: "b"}, {Context: "c", AppID: 9}}) {
		t.Fatalf("rules = %v", got)
	}
}
