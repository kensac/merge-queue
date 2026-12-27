package domain_test

import (
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// allReasons is every departure reason.
func allReasons() []domain.DepartureReason {
	var reasons []domain.DepartureReason
	for _, reason := range domain.WithdrawalReasons {
		reasons = append(reasons, reason)
	}
	for _, reason := range domain.EvictionReasons {
		reasons = append(reasons, reason)
	}
	return reasons
}

// A departed pull request's status comment ends with what to do for its
// reason, and a reason added without one would fall back to "Fix it", which
// is wrong for most.
func TestEveryDepartureReasonSaysWhatToDoNext(t *testing.T) {
	t.Parallel()
	seen := map[string]domain.DepartureReason{}
	for _, reason := range allReasons() {
		step := domain.NextStep(reason, "develop", "queue-me")
		if strings.HasPrefix(step, "Fix it") {
			t.Errorf("%q has no next step of its own: %s", reason.Text(), step)
		}
		if other, taken := seen[step]; taken {
			t.Errorf("%q and %q share a next step: %s", reason.Text(), other.Text(), step)
		}
		seen[step] = reason
		// The one departure labelling cannot undo must not suggest it.
		if names := strings.Contains(step, "`queue-me`"); names == (reason == domain.EvictedWorkflowChange) {
			t.Errorf("%q: next step names the queue label = %t: %s", reason.Text(), names, step)
		}
		if strings.Contains(step, "main") || strings.Contains(reason.Text(), "main") {
			t.Errorf("%q names main on a queue whose base is develop: %s", reason.Text(), step)
		}
		body := domain.DepartedComment(reason, "", "develop", "queue-me")
		if !strings.HasSuffix(body, "\n\n"+step) {
			t.Errorf("the departed comment for %q does not end with its next step:\n%s", reason.Text(), body)
		}
	}
}

// The steps that depend on the base branch name the configured one.
func TestTheNextStepNamesTheConfiguredBase(t *testing.T) {
	t.Parallel()
	for _, reason := range []domain.DepartureReason{
		domain.WithdrawnRetargeted, domain.EvictedConflict, domain.EvictedNoChanges,
	} {
		if step := domain.NextStep(reason, "develop", "queue-me"); !strings.Contains(step, "`develop`") {
			t.Errorf("%q: next step does not name the base: %s", reason.Text(), step)
		}
	}
}

// A reconcile on a base other than main tells an evicted pull request to
// rebase onto that base, in its comment, its commit status and the event.
func TestAnEvictionOnAnotherBaseNeverNamesMain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.settings.Base = "develop"
	f.pullRequest(1, func(pullRequest *domain.PullRequest) { pullRequest.BaseBranch = "develop" })
	f.queued(1)
	f.leftOut[1] = domain.LeftOut{Reason: domain.EvictedConflict, Detail: "conflicts with the base branch in a.go"}
	plan, _ := f.plan()
	var texts []string
	for _, event := range plan.Events {
		texts = append(texts, event.Describe())
	}
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case domain.WriteStatusComment:
			texts = append(texts, action.Body)
			if !strings.Contains(action.Body, "Rebase it onto `develop`") {
				t.Errorf("the status comment does not say to rebase onto develop:\n%s", action.Body)
			}
		case domain.SetCommitStatus:
			texts = append(texts, action.Description)
		}
	}
	for _, text := range texts {
		if strings.Contains(text, "main") {
			t.Errorf("names main on a queue whose base is develop: %s", text)
		}
	}
}
