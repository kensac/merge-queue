package domain

import (
	"fmt"
	"regexp"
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
	// AdmissionRules refuse a pull request whose title or body matches.
	AdmissionRules []*regexp.Regexp
	// AfterLandingWorkflows are dispatched on the base branch after a
	// landing, when a fast-forward by the queue's token starts no workflow.
	AfterLandingWorkflows []string
	// LandingStartsWorkflows: a fast-forward by the queue's token starts
	// workflows itself, so nothing is dispatched after a landing.
	LandingStartsWorkflows bool
}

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

// PriorityOf is a pull request's priority from its labels.
func (s Settings) PriorityOf(pullRequest *PullRequest) int {
	if pullRequest.HasLabel(s.HotfixLabel) {
		return 1
	}
	return 0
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
