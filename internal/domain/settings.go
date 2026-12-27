package domain

import (
	"fmt"
	"regexp"
	"slices"
	"time"
)

// Settings are the parts of the configuration the planner decides with.
// internal/config reads them from .github/merge-queue.toml.
type Settings struct {
	Base        BranchName
	QueueLabel  LabelName
	HotfixLabel LabelName
	// BatchBranchPrefix names batch branches: the prefix and the BatchID.
	BatchBranchPrefix string
	// LandingStyle is how each entry's change goes onto the base.
	LandingStyle LandingStyle
	Ordering     string
	Formation    string
	// HotfixPreempts: a waiting hotfix abandons the batches that do not
	// carry one.
	HotfixPreempts bool
	// DeleteHeadBranch: a landed pull request's head branch is deleted.
	DeleteHeadBranch bool
	// MaxBatchSize bounds every batch; 0 is no bound.
	MaxBatchSize int
	// BatchWait holds a batch that could still grow until its oldest entry
	// has waited this long, so more entries share one CI run ([batching]
	// wait). A hotfix is never held.
	BatchWait time.Duration
	// OwnChecks is what a pull request's own checks have to do with its
	// entry being batched ([batching] own_checks); OwnChecksAwait when unset.
	OwnChecks OwnChecksPolicy
	// AdaptiveBatchSize halves the batch size bound after a failed batch
	// and grows it by one after each landing ([batching] adaptive).
	AdaptiveBatchSize bool
	// IsolateLabel and IsolatePaths name pull requests tested in a batch of
	// their own ([batching] isolate_label, isolate_paths).
	IsolateLabel LabelName
	IsolatePaths []string
	// DashboardLabel marks the dashboard issue the queue keeps up to date,
	// when Dashboard is on ([dashboard] issue).
	Dashboard      bool
	DashboardLabel LabelName
	// FreezeLabel on an open issue or pull request freezes the queue.
	FreezeLabel LabelName
	// FailedCheckRetries is how many times a batch's failed checks are
	// rerun before it is bisected or its entry evicted ([checks] retries).
	FailedCheckRetries int
	// SecondStageChecks are required checks that only run once every other
	// required check passed on a batch: SecondStageWorkflows, dispatched on
	// the batch branch then ([checks] second_stage_workflows and
	// second_stage_checks).
	SecondStageChecks    []CheckName
	SecondStageWorkflows []string
	// OptimisticLanding lands a batch still testing when one built on it
	// passed ([checks] optimistic).
	OptimisticLanding bool
	// PendingFailureDepth is how many batches behind a failed batch are
	// waited for before bisecting it: one that passes shows the failure was
	// a flake ([checks] pending_failure_depth).
	PendingFailureDepth int
	// LanePaths are [lanes] paths: lane names to globs of the files that put
	// a pull request in them. LaneCommand, when set, decides instead.
	LanePaths   map[string][]string
	LaneCommand string
	// PriorityLevels name priorities ([priority] levels); a pull request
	// carrying PriorityLabelPrefix plus a level's name has that priority.
	PriorityLevels      map[string]int
	PriorityLabelPrefix string
	// AdmissionRules refuse a pull request whose title or body matches.
	AdmissionRules []*regexp.Regexp
	// AfterLandingWorkflows are dispatched on the base branch after a
	// landing, when a fast-forward by the queue's token starts no workflow.
	AfterLandingWorkflows []string
	// LandingStartsWorkflows: a fast-forward by the queue's token starts
	// workflows itself, so nothing is dispatched after a landing.
	LandingStartsWorkflows bool
}

// OwnChecksPolicy is what a pull request's own checks have to do with its
// entry being batched.
type OwnChecksPolicy string

const (
	// OwnChecksAwait makes an entry ready once its own checks passed.
	OwnChecksAwait OwnChecksPolicy = "await"
	// OwnChecksConcurrent makes an entry ready unless its own checks failed,
	// so its batch tests alongside them. They still evict it if they fail.
	OwnChecksConcurrent OwnChecksPolicy = "concurrent"
	// OwnChecksSupersede is OwnChecksConcurrent, and once the entry is in a
	// batch its own checks' workflow runs still going on its queued head are
	// cancelled: the batch tests what would land, and they would only hold
	// the runners its CI waits for.
	OwnChecksSupersede OwnChecksPolicy = "supersede"
)

// OwnChecksPolicies are the valid values of [batching] own_checks.
var OwnChecksPolicies = []OwnChecksPolicy{OwnChecksAwait, OwnChecksConcurrent, OwnChecksSupersede}

// awaitsOwnChecks: an entry waits for its own checks to pass before it is
// batched.
func (s Settings) awaitsOwnChecks() bool { return s.OwnChecks == "" || s.OwnChecks == OwnChecksAwait }

// landingStyle is the configured landing style, squash when unset.
func (s Settings) landingStyle() LandingStyle {
	if s.LandingStyle == "" {
		return SquashLanding
	}
	return s.LandingStyle
}

// QueueLabels are the labels that queue a pull request.
func (s Settings) QueueLabels() []LabelName { return []LabelName{s.QueueLabel, s.HotfixLabel} }

// BatchBranch is the branch of a batch.
func (s Settings) BatchBranch(id BatchID) BranchName {
	return BranchName(fmt.Sprintf("%s%d", s.BatchBranchPrefix, id))
}

// OwnRequirements are the requirements a pull request's own head is judged
// against: all but the second stage, which only runs on batches. Never
// empty: with nothing else required, it is all of them.
func (s Settings) OwnRequirements(requirements []CheckRequirement) []CheckRequirement {
	own := slices.DeleteFunc(slices.Clone(requirements), func(requirement CheckRequirement) bool {
		return slices.Contains(s.SecondStageChecks, requirement.Name)
	})
	if len(own) == 0 {
		return requirements
	}
	return own
}

// MinPriorityLevel and MaxPriorityLevel bound the levels [priority] levels
// can name. The range is a chosen one, wide enough to leave room between
// levels; what matters is that it ends below UrgentPriority.
const (
	MinPriorityLevel = -100
	MaxPriorityLevel = 100
)

// UrgentPriority is the priority of a hotfix, above every level [priority]
// can name. Only a hotfix is urgent: it is never held for more entries, and
// with hotfix_preempts it preempts batches that carry none. A level only
// orders the queue, so none may reach it.
const UrgentPriority = 1000

// A level that reached UrgentPriority would be taken for a hotfix: this does
// not compile unless UrgentPriority is above MaxPriorityLevel.
const _ = uint(UrgentPriority - MaxPriorityLevel - 1)

// PriorityOf is a pull request's priority from its labels: UrgentPriority
// with the hotfix label, else the highest of its priority labels' levels,
// else 0.
func (s Settings) PriorityOf(pullRequest *PullRequest) int {
	priority, labelled := 0, false
	for name, level := range s.PriorityLevels {
		if pullRequest.HasLabel(s.PriorityLabel(name)) && (!labelled || level > priority) {
			priority, labelled = level, true
		}
	}
	if pullRequest.HasLabel(s.HotfixLabel) && priority < UrgentPriority {
		priority = UrgentPriority
	}
	return priority
}

// PriorityLabel is the label of a priority level.
func (s Settings) PriorityLabel(level string) LabelName {
	return LabelName(s.PriorityLabelPrefix + level)
}

// PriorityLabels are the labels of every priority level.
func (s Settings) PriorityLabels() []LabelName {
	labels := make([]LabelName, 0, len(s.PriorityLevels))
	for name := range s.PriorityLevels {
		labels = append(labels, s.PriorityLabel(name))
	}
	slices.Sort(labels)
	return labels
}

// BrokenAdmissionRule is the first admission rule the pull request breaks,
// or "".
//
// The title and body become the entry commit's message, so a rule about what
// may appear in history is enforced before the commit exists.
func (s Settings) BrokenAdmissionRule(pullRequest *PullRequest) string {
	text := pullRequest.Title + "\n" + pullRequest.Body
	for _, rule := range s.AdmissionRules {
		if rule.MatchString(text) {
			return fmt.Sprintf("matches the rule `%s`", rule)
		}
	}
	return ""
}
