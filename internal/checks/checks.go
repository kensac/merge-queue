// Package checks decides which checks are required, and whether a commit has
// passed them.
//
// Required checks are discovered, not hardcoded: branch protection is read
// through whichever endpoint the token can see, rulesets are added, and the
// configured fallback is used only when nothing could be read. An empty set
// is an error, never a pass: a queue that thinks nothing is required would
// land anything.
package checks

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/kensac/merge-queue/internal/model"
)

// Required is a required context, and the app that must report it when
// protection says so (0: any app).
type Required struct {
	Context string
	AppID   int64
}

// State is a context's outcome.
type State string

// The outcomes a context can have.
const (
	Passed    State = "success"
	Running   State = "pending"
	Failed    State = "failure"
	Cancelled State = "cancelled"
)

// Context is one check run or commit status on a commit.
//
// Order sorts runs of the same name so the newest wins: a rerun replaces the
// run before it. It is the run's completion (or start) time, then its id.
type Context struct {
	Name  string
	State State
	AppID int64
	URL   string
	Order Order
	// RunID is the check run's id, for cancelling the workflow run behind it;
	// 0 for a commit status.
	RunID int64
}

// Order ranks runs of one check by time, then id.
type Order struct {
	Time string
	ID   int64
}

// Less reports whether o sorts before other.
func (o Order) Less(other Order) bool {
	if o.Time != other.Time {
		return o.Time < other.Time
	}
	return o.ID < other.ID
}

// ErrNoRequired is returned when there is nothing to judge a commit against.
var ErrNoRequired = errors.New("no required checks: refusing to judge a commit against nothing")

// CheckRunState maps a check run's status and conclusion to a State.
func CheckRunState(status, conclusion string) State {
	if strings.ToLower(status) != "completed" {
		return Running
	}
	switch strings.ToLower(conclusion) {
	case "success", "neutral", "skipped":
		return Passed
	case "cancelled":
		return Cancelled
	default:
		return Failed
	}
}

// StatusState maps a commit status state to a State.
func StatusState(state string) State {
	switch strings.ToLower(state) {
	case "success":
		return Passed
	case "pending", "expected":
		return Running
	default:
		return Failed
	}
}

// Evaluate reduces a commit's contexts to a verdict over the required checks.
//
// A required check with no run is pending, so a commit nobody has tested is
// never green. A cancelled run is pending too: it judged nothing, and the
// caller decides whether to start another.
func Evaluate(contexts []Context, required []Required) (model.CheckReport, error) {
	if len(required) == 0 {
		return model.CheckReport{}, ErrNoRequired
	}
	latest := map[string]Context{}
	for _, context := range contexts {
		for _, check := range required {
			if context.Name != check.Context {
				continue
			}
			if check.AppID != 0 && context.AppID != check.AppID {
				continue
			}
			current, seen := latest[check.Context]
			if !seen || current.Order.Less(context.Order) {
				latest[check.Context] = context
			}
		}
	}
	report := model.CheckReport{URLs: map[string]string{}}
	for _, check := range required {
		context, seen := latest[check.Context]
		if !seen {
			report.Pending = append(report.Pending, check.Context)
			continue
		}
		if context.URL != "" {
			report.URLs[check.Context] = context.URL
		}
		switch context.State {
		case Failed:
			report.Failing = append(report.Failing, check.Context)
		case Passed:
		case Cancelled:
			report.Pending = append(report.Pending, check.Context+" (cancelled)")
			report.Cancelled = append(report.Cancelled, check.Context)
		default:
			report.Pending = append(report.Pending, check.Context)
		}
	}
	switch {
	case len(report.Failing) > 0:
		report.Verdict = model.Failure
	case len(report.Pending) > 0:
		report.Verdict = model.Pending
	default:
		report.Verdict = model.Success
	}
	return report, nil
}

// Source reads required checks for a branch through one API. It returns
// ok=false when the token cannot see that API (so the next source is tried),
// and a possibly empty list when it could.
type Source func(branch string) (checks []Required, ok bool, err error)

// classic are the two endpoints that read the same classic protection.
var classic = []string{"protection", "branch"}

// Discover unions the required checks every readable source reports.
//
// Classic protection is readable through two endpoints (`protection` needs
// admin, `branch` does not always include it), so the first of those that
// answers is used, then rulesets are added on top: both apply to a push.
func Discover(branch string, sources []string, registry map[string]Source, fallback []string) ([]Required, error) {
	found := map[string]Required{}
	classicSeen := false
	for _, name := range sources {
		source, ok := registry[name]
		if !ok {
			known := make([]string, 0, len(registry))
			for key := range registry {
				known = append(known, key)
			}
			sort.Strings(known)
			return nil, fmt.Errorf("unknown check source %q; known: %s", name, strings.Join(known, ", "))
		}
		isClassic := slices.Contains(classic, name)
		if isClassic && classicSeen {
			continue
		}
		result, readable, err := source(branch)
		if err != nil {
			return nil, err
		}
		if !readable {
			slog.Info("check source not readable with this token", "source", name)
			continue
		}
		slog.Info("check source read", "source", name, "checks", contexts(result))
		if isClassic {
			classicSeen = true
		}
		for _, check := range result {
			existing, seen := found[check.Context]
			if !seen || (existing.AppID == 0 && check.AppID != 0) {
				found[check.Context] = check
			}
		}
	}
	if len(found) == 0 && len(fallback) > 0 {
		slog.Warn("no source reported required checks; using the configured fallback")
		for _, name := range fallback {
			found[name] = Required{Context: name}
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("could not discover any required check for %s; "+
			"set [checks] fallback in .github/merge-queue.toml", branch)
	}
	out := make([]Required, 0, len(found))
	for _, check := range found {
		out = append(out, check)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Context < out[j].Context })
	return out, nil
}

func contexts(checks []Required) []string {
	names := make([]string, len(checks))
	for i, check := range checks {
		names[i] = check.Context
	}
	return names
}

// Names lists the required checks' contexts.
func Names(checks []Required) []string { return contexts(checks) }

// ProtectionChecks is a `required_status_checks` object from either
// protection endpoint.
type ProtectionChecks struct {
	Contexts []string `json:"contexts"`
	Checks   []struct {
		Context string `json:"context"`
		AppID   *int64 `json:"app_id"`
	} `json:"checks"`
}

// FromProtection parses a `required_status_checks` object.
func FromProtection(payload ProtectionChecks) []Required {
	if len(payload.Checks) > 0 {
		out := make([]Required, len(payload.Checks))
		for i, item := range payload.Checks {
			out[i] = Required{Context: item.Context, AppID: deref(item.AppID)}
		}
		return out
	}
	out := make([]Required, len(payload.Contexts))
	for i, context := range payload.Contexts {
		out[i] = Required{Context: context}
	}
	return out
}

// Rule is one rule from the rules-for-a-branch endpoint.
type Rule struct {
	Type       string `json:"type"`
	Parameters struct {
		RequiredStatusChecks []struct {
			Context       string `json:"context"`
			IntegrationID *int64 `json:"integration_id"`
		} `json:"required_status_checks"`
	} `json:"parameters"`
}

// FromRules collects the required status checks of a branch's rules.
func FromRules(rules []Rule) []Required {
	var out []Required
	for _, rule := range rules {
		if rule.Type != "required_status_checks" {
			continue
		}
		for _, item := range rule.Parameters.RequiredStatusChecks {
			out = append(out, Required{Context: item.Context, AppID: deref(item.IntegrationID)})
		}
	}
	return out
}

func deref(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
