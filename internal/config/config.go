// Package config reads the queue's configuration from the repository's
// .github/merge-queue.toml.
//
// Every knob that bounds the queue's behaviour must either be measured at run
// time or carry a stated reason in the file. A number with no reason beside it
// is refused at load, so a limit cannot be picked and forgotten.
package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

// DefaultPath is where the configuration lives in the calling repository.
const DefaultPath = ".github/merge-queue.toml"

// Error is a configuration the queue refuses to run with.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errorf(format string, args ...any) error {
	return &Error{fmt.Sprintf(format, args...)}
}

// Config is the queue's configuration: the planner's Settings, and what the
// adapters and the command line read with.
type Config struct {
	domain.Settings
	StateBranch domain.BranchName
	StatePath   string
	// Comment commands are honoured from these author associations only.
	CommandAssociations []string

	// RunnerConcurrency is the plan's concurrent-job limit. The number of
	// batches tested at once is derived from it and the measured jobs per
	// attempt, unless ConcurrentBatches overrides it with a reason.
	RunnerConcurrency int
	ConcurrentBatches int // 0: measured

	RequirementSources   []domain.RequirementSource
	FallbackRequirements []domain.CheckName
	// Notify names, for each kind of destination, the environment variable
	// holding its URL; NotifySecret and NotifyToken the ones holding the
	// webhook's signing secret and ntfy's token. NotifyEvents are the kinds
	// of event sent (empty: all).
	Notify                    map[notify.Kind]string
	NotifySecret, NotifyToken string
	NotifyEvents              []string
	// The workflows that produce the required checks. No default: they are
	// the repository's own, and a batch is judged by nothing else.
	CheckWorkflows []string
}

// Default is the configuration every key falls back to.
func Default() Config {
	return Config{
		Settings: domain.Settings{
			Base:                "main",
			QueueLabel:          "ready-to-merge",
			HotfixLabel:         "ready-to-merge:hotfix",
			BatchBranchPrefix:   "merge-queue/batch-",
			LandingStyle:        domain.SquashLanding,
			OwnChecks:           domain.OwnChecksAwait,
			Ordering:            "priority-fifo",
			Formation:           "greedy",
			DeleteHeadBranch:    true,
			PriorityLabelPrefix: "priority:",
			FreezeLabel:         "merge-queue:freeze",
			DashboardLabel:      "merge-queue:dashboard",
		},
		StateBranch:         "merge-queue/state",
		StatePath:           "state.json",
		CommandAssociations: []string{"OWNER", "MEMBER", "COLLABORATOR"},
		RunnerConcurrency:   20,
		RequirementSources:  domain.RequirementSources,
	}
}

// authorAssociations are the values GitHub gives a comment's
// author_association (its CommentAuthorAssociation). One misspelt in
// [queue] command_associations would match nobody, and silently shut its
// people out of /queue.
var authorAssociations = []string{
	"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN", "NONE",
}

var known = map[string][]string{
	"queue": {
		"base", "label", "hotfix_label", "batch_branch_prefix", "state_branch", "state_path",
		"landing", "ordering", "formation", "hotfix_preempts", "delete_head_branch", "command_associations",
		"freeze_label",
	},
	"capacity": {
		"runner_concurrency", "runner_concurrency_reason",
		"concurrent_batches", "concurrent_batches_reason",
		"max_batch_size", "max_batch_size_reason",
	},
	"checks": {"sources", "fallback", "required", "workflows", "after_land_dispatch", "retries", "retries_reason",
		"optimistic", "pending_failure_depth", "pending_failure_depth_reason",
		"second_stage_workflows", "second_stage_checks",
	},
	"admission": {"reject_patterns"},
	"batching":  {"wait", "wait_reason", "own_checks", "adaptive", "isolate_label", "isolate_paths"},
	"priority":  {"levels", "label_prefix"},
	"lanes":     {"paths", "command"},
	"dashboard": {"issue", "label"},
	"notify":    {"slack", "discord", "ntfy", "webhook", "webhook_secret", "ntfy_token", "events"},
}

// misplaced quotes unknown keys, saying of each that another table knows
// which one: a key under the wrong heading is the likeliest unknown key.
func misplaced(keys []string) []string {
	described := make([]string, len(keys))
	for i, key := range keys {
		described[i] = fmt.Sprintf("%q", key)
		for _, name := range slices.Sorted(maps.Keys(known)) {
			if slices.Contains(known[name], key) {
				described[i] += fmt.Sprintf(" (a [%s] key)", name)
				break
			}
		}
	}
	return described
}

// Load reads and checks the configuration file.
func Load(path string) (Config, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("reading the configuration: %w", err)
	}
	return ParseTOML(string(text))
}

// ParseTOML parses and checks a configuration's text.
func ParseTOML(text string) (Config, error) {
	var data map[string]any
	if _, err := toml.Decode(text, &data); err != nil {
		return Config{}, errorf("not valid TOML: %v", err)
	}
	return Parse(data)
}

// Parse checks a decoded configuration and fills in the defaults.
func Parse(data map[string]any) (Config, error) {
	var sections []string
	for name := range data {
		if _, ok := known[name]; !ok {
			sections = append(sections, name)
		}
	}
	if len(sections) > 0 {
		sort.Strings(sections)
		return Config{}, errorf("unknown sections: %s; known: %s", quoteAll(sections),
			strings.Join(slices.Sorted(maps.Keys(known)), ", "))
	}
	tables := map[string]table{}
	for name, keys := range known {
		raw, present := data[name]
		values, ok := raw.(map[string]any)
		if present && !ok {
			return Config{}, errorf("[%s] must be a table", name)
		}
		var unknown []string
		for key := range values {
			if !slices.Contains(keys, key) {
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return Config{}, errorf("unknown keys in [%s]: %s; docs/configuration.md lists every key",
				name, strings.Join(misplaced(unknown), ", "))
		}
		tables[name] = table{name, values}
	}
	c := Default()
	var errs []error
	collect := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	// Reference says which keys bound behaviour with a number, so the
	// documented keys and the refused ones are the same.
	for _, key := range Reference {
		if key.Reasoned {
			collect(tables[key.Table].needsReason(key.Name))
		}
	}
	queue, capacity, checks, admission := tables["queue"], tables["capacity"], tables["checks"], tables["admission"]
	batching := tables["batching"]
	base, label, hotfix, stateBranch := string(c.Base), string(c.QueueLabel), string(c.HotfixLabel), string(c.StateBranch)
	collect(queue.str("base", &base))
	collect(queue.str("label", &label))
	collect(queue.str("hotfix_label", &hotfix))
	collect(queue.str("batch_branch_prefix", &c.BatchBranchPrefix))
	collect(queue.str("state_branch", &stateBranch))
	collect(queue.str("state_path", &c.StatePath))
	landing := string(c.LandingStyle)
	collect(queue.str("landing", &landing))
	if parsed, err := domain.LandingStyleNamed(landing); err != nil {
		collect(errorf("[queue] landing: %v", err))
	} else {
		c.LandingStyle = parsed
	}
	collect(queue.str("ordering", &c.Ordering))
	collect(queue.str("formation", &c.Formation))
	collect(queue.boolean("hotfix_preempts", &c.HotfixPreempts))
	collect(queue.boolean("delete_head_branch", &c.DeleteHeadBranch))
	collect(queue.strs("command_associations", &c.CommandAssociations))
	freeze := string(c.FreezeLabel)
	collect(queue.str("freeze_label", &freeze))
	c.FreezeLabel = domain.LabelName(freeze)
	c.Base, c.QueueLabel, c.HotfixLabel = domain.BranchName(base), domain.LabelName(label), domain.LabelName(hotfix)
	c.StateBranch = domain.BranchName(stateBranch)
	collect(capacity.integer("runner_concurrency", &c.RunnerConcurrency))
	collect(capacity.integer("concurrent_batches", &c.ConcurrentBatches))
	collect(capacity.integer("max_batch_size", &c.MaxBatchSize))
	var sources, fallback, required []string
	collect(checks.strs("sources", &sources))
	collect(checks.strs("fallback", &fallback))
	collect(checks.strs("required", &required))
	collect(checks.strs("workflows", &c.CheckWorkflows))
	collect(checks.strs("after_land_dispatch", &c.AfterLandingWorkflows))
	collect(checks.integer("retries", &c.FailedCheckRetries))
	collect(checks.boolean("optimistic", &c.OptimisticLanding))
	var secondStage []string
	collect(checks.strs("second_stage_checks", &secondStage))
	for _, name := range secondStage {
		c.SecondStageChecks = append(c.SecondStageChecks, domain.CheckName(name))
	}
	collect(checks.strs("second_stage_workflows", &c.SecondStageWorkflows))
	if (len(c.SecondStageChecks) == 0) != (len(c.SecondStageWorkflows) == 0) {
		collect(errorf("[checks] second_stage_workflows and second_stage_checks go together: the workflows the queue dispatches, and the required checks they report"))
	}
	collect(checks.integer("pending_failure_depth", &c.PendingFailureDepth))
	if c.FailedCheckRetries > 5 {
		collect(errorf("[checks] retries: %d reruns of a failed batch is too many to be about flakes; at most 5", c.FailedCheckRetries))
	}
	if sources != nil {
		c.RequirementSources = nil
		for _, source := range sources {
			if !slices.Contains(domain.RequirementSources, domain.RequirementSource(source)) {
				collect(errorf("[checks] sources: unknown source %q; known: protection, branch, rulesets", source))
				continue
			}
			c.RequirementSources = append(c.RequirementSources, domain.RequirementSource(source))
		}
	}
	for _, name := range fallback {
		c.FallbackRequirements = append(c.FallbackRequirements, domain.CheckName(name))
	}
	collect(requireExplicitly(&c, required, sources != nil || fallback != nil))
	collect(parseBatching(batching, &c))
	collect(parsePriority(tables["priority"], &c))
	collect(parseLanes(tables["lanes"], &c))
	collect(parseNotify(tables["notify"], &c))
	collect(tables["dashboard"].boolean("issue", &c.Dashboard))
	dashboardLabel := string(c.DashboardLabel)
	collect(tables["dashboard"].str("label", &dashboardLabel))
	c.DashboardLabel = domain.LabelName(dashboardLabel)
	var patterns []string
	collect(admission.strs("reject_patterns", &patterns))
	for _, pattern := range patterns {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			collect(errorf("[admission] reject_patterns: bad pattern %q: %v", pattern, err))
			continue
		}
		c.AdmissionRules = append(c.AdmissionRules, compiled)
	}
	if _, err := domain.OrderingNamed(c.Ordering); err != nil {
		collect(errorf("[queue] ordering: %v", err))
	}
	if _, err := domain.FormationNamed(c.Formation); err != nil {
		collect(errorf("[queue] formation: %v", err))
	}
	for i, association := range c.CommandAssociations {
		c.CommandAssociations[i] = strings.ToUpper(association)
		if !slices.Contains(authorAssociations, c.CommandAssociations[i]) {
			collect(errorf("[queue] command_associations: %q is none of %s",
				association, strings.Join(authorAssociations, ", ")))
		}
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return c, c.check()
}

func (c *Config) check() error {
	switch {
	case c.Base == "":
		return errorf("[queue] base must name a branch")
	case c.QueueLabel == "" || c.HotfixLabel == "":
		return errorf("[queue] label and hotfix_label must not be empty")
	case c.QueueLabel.Is(c.HotfixLabel):
		return errorf("[queue] label and hotfix_label must differ; GitHub matches labels without regard to case")
	case c.FreezeLabel == "" || c.FreezeLabel.Is(c.QueueLabel) || c.FreezeLabel.Is(c.HotfixLabel):
		return errorf("[queue] freeze_label must be a label of its own")
	case c.DashboardLabel == "" || slices.ContainsFunc([]domain.LabelName{c.QueueLabel, c.HotfixLabel, c.FreezeLabel}, c.DashboardLabel.Is):
		return errorf("[dashboard] label must be a label of its own")
	case c.BatchBranchPrefix == "":
		return errorf("[queue] batch_branch_prefix must not be empty: it is how the queue tells its batch branches from others")
	case c.StateBranch == "" || c.StatePath == "":
		return errorf("[queue] state_branch and state_path must not be empty")
	case strings.HasPrefix(string(c.StateBranch), c.BatchBranchPrefix):
		return errorf("[queue] state_branch %q starts with batch_branch_prefix %q: the state branch must not "+
			"look like a batch branch, which the queue deletes when no batch owns it", c.StateBranch, c.BatchBranchPrefix)
	case len(c.CheckWorkflows) == 0:
		return errorf("[checks] workflows must name the workflows that produce required checks, " +
			"by file name in .github/workflows, like [\"ci.yml\"]")
	}
	return nil
}

type table struct {
	name   string
	values map[string]any
}

func (t table) str(key string, into *string) error {
	raw, ok := t.values[key]
	if !ok {
		return nil
	}
	value, ok := raw.(string)
	if !ok {
		return errorf("[%s] %s must be a string, not %v", t.name, key, raw)
	}
	*into = value
	return nil
}

func (t table) boolean(key string, into *bool) error {
	raw, ok := t.values[key]
	if !ok {
		return nil
	}
	value, ok := raw.(bool)
	if !ok {
		return errorf("[%s] %s must be true or false, not %v", t.name, key, raw)
	}
	*into = value
	return nil
}

func (t table) integer(key string, into *int) error {
	raw, ok := t.values[key]
	if !ok {
		return nil
	}
	value, ok := raw.(int64)
	if ok && value == 0 {
		// Zero is how the reference shows some defaults (retries), and
		// reads as "off": say how to ask for that.
		return errorf("[%s] %s must be a positive integer, not 0; leave it out for the default", t.name, key)
	}
	if !ok || value < 1 {
		return errorf("[%s] %s must be a positive integer, not %v", t.name, key, raw)
	}
	*into = int(value)
	return nil
}

func (t table) strs(key string, into *[]string) error {
	raw, ok := t.values[key]
	if !ok {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		return errorf("[%s] %s must be a list of strings, not %v", t.name, key, raw)
	}
	values := make([]string, 0, len(items))
	for _, item := range items {
		value, ok := item.(string)
		if !ok {
			return errorf("[%s] %s must be a list of strings; %v is not a string", t.name, key, item)
		}
		values = append(values, value)
	}
	*into = values
	return nil
}

// needsReason refuses a key that is set with no non-blank `<name>_reason`
// beside it.
func (t table) needsReason(key string) error {
	if _, ok := t.values[key]; !ok {
		return nil
	}
	reason, _ := t.values[key+"_reason"].(string)
	if strings.TrimSpace(reason) == "" {
		return errorf("[%s] %s needs %s_reason saying why", t.name, key, key)
	}
	return nil
}

func quoteAll(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = fmt.Sprintf("%q", item)
	}
	return strings.Join(quoted, ", ")
}

// parseBatching reads [batching]: how batches wait for more entries, adapt
// their size, and isolate pull requests.
func parseBatching(batching table, c *Config) error {
	var errs []error
	collect := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	var wait string
	if _, quoted := batching.values["wait"].(string); batching.values["wait"] != nil && !quoted {
		// A bare number is the likeliest mistake, and has no unit.
		collect(errorf("[batching] wait must be a duration in quotes, like \"5m\", not %v", batching.values["wait"]))
	} else {
		collect(batching.str("wait", &wait))
	}
	if wait != "" {
		duration, err := time.ParseDuration(wait)
		switch {
		case err != nil:
			collect(errorf("[batching] wait: %q is not a duration like \"5m\"", wait))
		case duration < 0 || duration > 24*time.Hour:
			collect(errorf("[batching] wait: %s is not between 0 and 24h", wait))
		default:
			c.BatchWait = duration
		}
	}
	ownChecks := string(c.OwnChecks)
	collect(batching.str("own_checks", &ownChecks))
	if !slices.Contains(domain.OwnChecksPolicies, domain.OwnChecksPolicy(ownChecks)) {
		collect(errorf("[batching] own_checks: %q is not one of \"await\", \"concurrent\" or \"supersede\"", ownChecks))
	} else {
		c.OwnChecks = domain.OwnChecksPolicy(ownChecks)
	}
	collect(batching.boolean("adaptive", &c.AdaptiveBatchSize))
	isolateLabel := string(c.IsolateLabel)
	collect(batching.str("isolate_label", &isolateLabel))
	c.IsolateLabel = domain.LabelName(isolateLabel)
	collect(batching.strs("isolate_paths", &c.IsolatePaths))
	for _, pattern := range c.IsolatePaths {
		if err := checkGlob(pattern); err != nil {
			collect(errorf("[batching] isolate_paths: %v", err))
		}
	}
	return errors.Join(errs...)
}

// parsePriority reads [priority]: named levels, each a label.
func parsePriority(priority table, c *Config) error {
	var errs []error
	if err := priority.str("label_prefix", &c.PriorityLabelPrefix); err != nil {
		errs = append(errs, err)
	}
	raw, ok := priority.values["levels"]
	if !ok {
		return errors.Join(errs...)
	}
	levels, isTable := raw.(map[string]any)
	if !isTable {
		return errors.Join(append(errs, errorf("[priority] levels must be a table of names to whole numbers, like { high = 2, low = -1 }"))...)
	}
	c.PriorityLevels = map[string]int{}
	names := slices.Sorted(maps.Keys(levels))
	for i, name := range names {
		level, isInt := levels[name].(int64)
		switch {
		case !isInt:
			errs = append(errs, errorf("[priority] levels: %q must be a whole number", name))
		case strings.EqualFold(name, "none") || name == "" || strings.ContainsAny(name, " \t,"):
			errs = append(errs, errorf("[priority] levels: %q cannot name a level", name))
		case level < -100 || level > 100:
			errs = append(errs, errorf("[priority] levels: %q is %d, not between -100 and 100", name, level))
		default:
			c.PriorityLevels[name] = int(level)
		}
		// GitHub matches label names without regard to case, so these would
		// be one label.
		for _, earlier := range names[:i] {
			if strings.EqualFold(earlier, name) {
				errs = append(errs, errorf("[priority] levels: %q and %q name the same label", earlier, name))
			}
		}
	}
	return errors.Join(errs...)
}

// requireExplicitly applies [checks] required: the required checks, listed
// instead of read from branch protection, for a repository without it.
func requireExplicitly(c *Config, required []string, readsProtection bool) error {
	if required == nil {
		return nil
	}
	if readsProtection {
		return errorf("[checks] required lists the required checks, so sources and fallback, which read them from protection, do not apply: drop them")
	}
	if len(required) == 0 {
		return errorf("[checks] required must name at least one check: a batch is judged by nothing else")
	}
	c.RequirementSources = nil
	c.FallbackRequirements = nil
	for _, name := range required {
		c.FallbackRequirements = append(c.FallbackRequirements, domain.CheckName(name))
	}
	for _, name := range c.SecondStageChecks {
		if !slices.Contains(c.FallbackRequirements, name) {
			return errorf("[checks] second_stage_checks: %s is not in required; the second stage's checks are required checks", name)
		}
	}
	return nil
}

// variableName is an environment variable's name. A URL in its place is a
// secret about to be committed.
var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func parseNotify(t table, c *Config) error {
	var errs []error
	variable := func(key string, into *string) {
		if err := t.str(key, into); err != nil {
			errs = append(errs, err)
		} else if *into != "" && !variableName.MatchString(*into) {
			errs = append(errs, errorf("[notify] %s names the environment variable holding the secret, not the secret itself: "+
				"set it from a repository secret in the action step's env, and name it here", key))
			*into = ""
		}
	}
	c.Notify = map[notify.Kind]string{}
	for _, kind := range notify.Kinds {
		var name string
		if variable(string(kind), &name); name != "" {
			c.Notify[kind] = name
		}
	}
	variable("webhook_secret", &c.NotifySecret)
	variable("ntfy_token", &c.NotifyToken)
	if err := t.strs("events", &c.NotifyEvents); err != nil {
		errs = append(errs, err)
	}
	for _, event := range c.NotifyEvents {
		if !slices.Contains(notify.EventKinds, event) {
			errs = append(errs, errorf("[notify] events: %q is none of %s", event, strings.Join(notify.EventKinds, ", ")))
		}
	}
	if c.NotifySecret != "" && c.Notify[notify.Webhook] == "" {
		errs = append(errs, errorf("[notify] webhook_secret signs the webhook, so it needs webhook"))
	}
	if c.NotifyToken != "" && c.Notify[notify.Ntfy] == "" {
		errs = append(errs, errorf("[notify] ntfy_token needs ntfy"))
	}
	return errors.Join(errs...)
}

// parseLanes reads [lanes]: lanes by path globs, or a command that names
// them.
func parseLanes(lanes table, c *Config) error {
	var errs []error
	if err := lanes.str("command", &c.LaneCommand); err != nil {
		errs = append(errs, err)
	}
	raw, ok := lanes.values["paths"]
	if !ok {
		return errors.Join(errs...)
	}
	if c.LaneCommand != "" {
		return errors.Join(append(errs, errorf("[lanes] has both paths and command; the command decides, so drop one"))...)
	}
	paths, isTable := raw.(map[string]any)
	if !isTable {
		return errors.Join(append(errs, errorf(`[lanes] paths must be a table of lane names to globs, like { web = ["web/**"] }`))...)
	}
	c.LanePaths = map[string][]string{}
	for name, value := range paths {
		if name == "" || strings.ContainsAny(name, "+ \t") {
			errs = append(errs, errorf("[lanes] paths: %q cannot name a lane", name))
			continue
		}
		var patterns []string
		if err := (table{"lanes", map[string]any{name: value}}).strs(name, &patterns); err != nil {
			errs = append(errs, errorf("[lanes] paths: %s must be a list of globs", name))
			continue
		}
		for _, pattern := range patterns {
			if err := checkGlob(pattern); err != nil {
				errs = append(errs, errorf("[lanes] paths: %s: %v", name, err))
			}
		}
		c.LanePaths[name] = patterns
	}
	return errors.Join(errs...)
}

// checkGlob refuses a glob path.Match would refuse in any segment.
func checkGlob(pattern string) error {
	for _, segment := range strings.Split(pattern, "/") {
		if _, err := path.Match(segment, ""); err != nil {
			return fmt.Errorf("bad pattern %q: %w", pattern, err)
		}
	}
	return nil
}
