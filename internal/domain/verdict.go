package domain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// CheckState is a check's outcome.
type CheckState string

// The states a check can be in.
const (
	CheckPassed    CheckState = "passed"
	CheckRunning   CheckState = "running"
	CheckFailed    CheckState = "failed"
	CheckCancelled CheckState = "cancelled"
)

// Check is one check run or commit status GitHub reports on a commit.
type Check struct {
	Name  CheckName
	State CheckState
	// App is the GitHub App that reported it (0 for a commit status).
	App  int64
	Link string
	// Reported orders checks of the same name: the newest replaces the
	// rest, as a rerun replaces the run before it. It is when the check
	// completed (or started), then its id.
	Reported CheckOrder
	// CheckRun is the check run's id; 0 for a commit status.
	CheckRun CheckRunID
}

// CheckOrder ranks checks of one name by time, then id.
type CheckOrder struct {
	Time string
	ID   int64
}

func (o CheckOrder) before(other CheckOrder) bool {
	if o.Time != other.Time {
		return o.Time < other.Time
	}
	return o.ID < other.ID
}

// CheckStateOfRun maps a check run's status and conclusion to a CheckState.
func CheckStateOfRun(status, conclusion string) CheckState {
	if !strings.EqualFold(status, "completed") {
		return CheckRunning
	}
	switch strings.ToLower(conclusion) {
	case "success", "neutral", "skipped":
		return CheckPassed
	case "cancelled":
		return CheckCancelled
	default:
		return CheckFailed
	}
}

// CheckStateOfStatus maps a commit status's state to a CheckState.
func CheckStateOfStatus(state string) CheckState {
	switch strings.ToLower(state) {
	case "success":
		return CheckPassed
	case "pending", "expected":
		return CheckRunning
	default:
		return CheckFailed
	}
}

// CheckRequirement is a check the base branch requires: a name, and the app
// that must report it when protection says so (0: any).
type CheckRequirement struct {
	Name CheckName
	App  int64
}

// Outcome is what a commit's checks add up to.
type Outcome string

// The outcomes.
const (
	Passed  Outcome = "passed"
	Pending Outcome = "pending"
	Failed  Outcome = "failed"
)

// Verdict is a commit's checks judged against the CheckRequirements.
type Verdict struct {
	Outcome Outcome
	// Failed, Pending and Cancelled name the requirements in each state; a
	// cancelled one is also pending, since it judged nothing.
	Failed    []CheckName
	Pending   []CheckName
	Cancelled []CheckName
	// Newest is each requirement's newest check, with its link.
	Newest map[CheckName]Check
}

// Describe is the verdict as a phrase.
func (v Verdict) Describe() string {
	switch v.Outcome {
	case Passed:
		return "all required checks passed"
	case Failed:
		return "failed: " + joinNames(v.Failed)
	}
	var waiting []string
	for _, name := range v.Pending {
		if slices.Contains(v.Cancelled, name) {
			waiting = append(waiting, string(name)+" (cancelled)")
		} else {
			waiting = append(waiting, string(name))
		}
	}
	return "waiting on: " + strings.Join(waiting, ", ")
}

// DescribeFailure names the failed requirements, linked to their checks.
func (v Verdict) DescribeFailure() string {
	if len(v.Failed) == 0 {
		return ""
	}
	parts := make([]string, len(v.Failed))
	for i, name := range v.Failed {
		if link := v.Newest[name].Link; link != "" {
			parts[i] = fmt.Sprintf("[%s](%s)", name, link)
		} else {
			parts[i] = string(name)
		}
	}
	return "failed: " + strings.Join(parts, ", ")
}

// FirstLink is the link of the alphabetically first requirement whose
// newest check has one.
func (v Verdict) FirstLink() string {
	var names []CheckName
	for name, check := range v.Newest {
		if check.Link != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	return v.Newest[names[0]].Link
}

func joinNames(names []CheckName) string {
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = string(name)
	}
	return strings.Join(parts, ", ")
}

// ErrNoCheckRequirements is a judgement against nothing.
var ErrNoCheckRequirements = errors.New("no check requirements: refusing to judge a commit against nothing")

// Judge reduces a commit's checks to a verdict over the requirements.
//
// A requirement with no check is pending, so a commit nobody has tested is
// never passed. A cancelled check is pending too: it judged nothing, and the
// caller decides whether to start another.
func Judge(checks []Check, requirements []CheckRequirement) (Verdict, error) {
	if len(requirements) == 0 {
		return Verdict{}, ErrNoCheckRequirements
	}
	newest := map[CheckName]Check{}
	for _, check := range checks {
		for _, requirement := range requirements {
			if check.Name != requirement.Name || (requirement.App != 0 && check.App != requirement.App) {
				continue
			}
			if current, seen := newest[requirement.Name]; !seen || current.Reported.before(check.Reported) {
				newest[requirement.Name] = check
			}
		}
	}
	verdict := Verdict{Newest: newest}
	for _, requirement := range requirements {
		check, seen := newest[requirement.Name]
		if !seen {
			verdict.Pending = append(verdict.Pending, requirement.Name)
			continue
		}
		switch check.State {
		case CheckFailed:
			verdict.Failed = append(verdict.Failed, requirement.Name)
		case CheckPassed:
		case CheckCancelled:
			verdict.Pending = append(verdict.Pending, requirement.Name)
			verdict.Cancelled = append(verdict.Cancelled, requirement.Name)
		default:
			verdict.Pending = append(verdict.Pending, requirement.Name)
		}
	}
	switch {
	case len(verdict.Failed) > 0:
		verdict.Outcome = Failed
	case len(verdict.Pending) > 0:
		verdict.Outcome = Pending
	default:
		verdict.Outcome = Passed
	}
	return verdict, nil
}

var actionsJobLink = regexp.MustCompile(`^https://[^/]+/[^/]+/[^/]+/actions/runs/(\d+)(?:/|$)`)

// WorkflowRunOf is the Actions workflow run a check's link points into, or
// 0 when the check is not from Actions.
func WorkflowRunOf(check Check) WorkflowRunID {
	match := actionsJobLink.FindStringSubmatch(check.Link)
	if match == nil {
		return 0
	}
	id, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0 // too large to be a workflow run's id
	}
	return WorkflowRunID(id)
}

// WorkflowRunsToRerun are the Actions workflow runs of the verdict's failed
// and cancelled checks, each once: those a new attempt of the commit would
// rerun.
func (v Verdict) WorkflowRunsToRerun() []WorkflowRunID {
	var runs []WorkflowRunID
	for _, name := range slices.Concat(v.Failed, v.Cancelled) {
		if run := WorkflowRunOf(v.Newest[name]); run != 0 && !slices.Contains(runs, run) {
			runs = append(runs, run)
		}
	}
	return runs
}

// RequirementSource names an API that check requirements are read from.
type RequirementSource string

// The sources of check requirements. Protection and Branch read the same
// classic branch protection (Protection needs admin; Branch does not always
// include it); Rulesets adds the rules that apply to the branch.
const (
	SourceProtection RequirementSource = "protection"
	SourceBranch     RequirementSource = "branch"
	SourceRulesets   RequirementSource = "rulesets"
)

// RequirementSources is every source, in the order to read them.
var RequirementSources = []RequirementSource{SourceProtection, SourceBranch, SourceRulesets}

// RequirementReading is what one source said: Readable is false when the
// token cannot see it.
type RequirementReading struct {
	Source       RequirementSource
	Readable     bool
	Requirements []CheckRequirement
}

// ErrNoRequirementsFound is a base branch with no discoverable requirement
// and no fallback.
var ErrNoRequirementsFound = errors.New("could not discover any check requirement")

// SkipsSource reports whether a source need not be read given the readings
// so far: classic protection is read through the first of its two
// endpoints that answers.
func SkipsSource(source RequirementSource, readings []RequirementReading) bool {
	if source != SourceProtection && source != SourceBranch {
		return false
	}
	return slices.ContainsFunc(readings, func(reading RequirementReading) bool {
		return reading.Readable && (reading.Source == SourceProtection || reading.Source == SourceBranch)
	})
}

// CombineRequirements unions what every readable source reported, keeping an
// app-bound requirement over an unbound one of the same name, and uses the
// fallback only when no source reported any. An empty result is an error.
func CombineRequirements(readings []RequirementReading, fallback []CheckName) ([]CheckRequirement, error) {
	found := map[CheckName]CheckRequirement{}
	for _, reading := range readings {
		if !reading.Readable {
			continue
		}
		for _, requirement := range reading.Requirements {
			existing, seen := found[requirement.Name]
			if !seen || (existing.App == 0 && requirement.App != 0) {
				found[requirement.Name] = requirement
			}
		}
	}
	if len(found) == 0 {
		for _, name := range fallback {
			found[name] = CheckRequirement{Name: name}
		}
	}
	if len(found) == 0 {
		// The first error of a repository without protection: name the key
		// the README gives for it, not only the fallback.
		return nil, fmt.Errorf("%w: no source in [checks] sources reports a required status check on the base branch. "+
			"Require the checks in branch protection or a ruleset, or, without either, list them in "+
			"[checks] required in .github/merge-queue.toml", ErrNoRequirementsFound)
	}
	out := make([]CheckRequirement, 0, len(found))
	for _, requirement := range found {
		out = append(out, requirement)
	}
	slices.SortFunc(out, func(a, b CheckRequirement) int { return strings.Compare(string(a.Name), string(b.Name)) })
	return out, nil
}

// RequirementNames lists the requirements' names.
func RequirementNames(requirements []CheckRequirement) []CheckName {
	out := make([]CheckName, len(requirements))
	for i, requirement := range requirements {
		out[i] = requirement.Name
	}
	return out
}
