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

// The limits the parser holds a file to, and the one number it defaults.
const (
	// defaultRunnerConcurrency is the least GitHub gives: GitHub-hosted
	// runners for a public repository owned by a Free user account run at
	// most 20 jobs at once. A larger plan says so in the file.
	defaultRunnerConcurrency = 20
	// MaxFailedCheckRetries bounds [checks] retries. Reruns are for flakes,
	// and a check that fails this many times running is not one.
	MaxFailedCheckRetries = 5
	// MaxBatchWait bounds [batching] wait. A batch is held so that entries
	// arriving soon share its CI run; a hold past a day is a mistyped unit.
	MaxBatchWait = 24 * time.Hour
)

// authorAssociations are the values GitHub gives a comment's
// author_association: how its author relates to the repository
// (https://docs.github.com/en/graphql/reference/enums#commentauthorassociation).
// A name outside them matches no author, so every command would be dropped.
var authorAssociations = []string{
	"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR", "FIRST_TIMER", "MANNEQUIN", "NONE",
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
			Ordering:            domain.OrderingPriorityFIFO,
			Formation:           domain.FormationGreedy,
			DeleteHeadBranch:    true,
			PriorityLabelPrefix: "priority:",
			FreezeLabel:         "merge-queue:freeze",
			DashboardLabel:      "merge-queue:dashboard",
		},
		StateBranch:         "merge-queue/state",
		StatePath:           "state.json",
		CommandAssociations: []string{"OWNER", "MEMBER", "COLLABORATOR"},
		RunnerConcurrency:   defaultRunnerConcurrency,
		RequirementSources:  domain.RequirementSources,
	}
}

// tableNames are the tables the parser accepts, in the order of Reference,
// and known every key of each: the keys of Reference, and the reason beside
// each number that needs one. Reference is the one list, so a key cannot be
// accepted and undocumented.
var tableNames, known = knownKeys()

func knownKeys() (names []string, keys map[string][]string) {
	keys = map[string][]string{}
	for _, key := range Reference {
		if _, seen := keys[key.Table]; !seen {
			names = append(names, key.Table)
		}
		keys[key.Table] = append(keys[key.Table], key.Name)
		if key.Reasoned {
			keys[key.Table] = append(keys[key.Table], key.Name+reasonSuffix)
		}
	}
	return names, keys
}

// reasonSuffix names the key holding the reason for a number: wait_reason
// beside wait.
const reasonSuffix = "_reason"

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

// problems collects what is wrong with a configuration, so every problem is
// reported at once.
type problems []error

func (p *problems) add(err error) {
	if err != nil {
		*p = append(*p, err)
	}
}

func (p problems) err() error { return errors.Join(p...) }

// Parse checks a decoded configuration and fills in the defaults.
func Parse(data map[string]any) (Config, error) {
	c := Default()
	var found problems
	tables := tablesOf(data, &found)
	// Reference says which keys bound behaviour with a number, so the
	// documented keys and the refused ones are the same.
	for _, key := range Reference {
		if key.Reasoned {
			found.add(tables[key.Table].needsReason(key.Name))
		}
	}
	found.add(parseQueue(tables["queue"], &c))
	found.add(parseCapacity(tables["capacity"], &c))
	found.add(parseChecks(tables["checks"], &c))
	found.add(parseBatching(tables["batching"], &c))
	found.add(parsePriority(tables["priority"], &c))
	found.add(parseLanes(tables["lanes"], &c))
	found.add(parseNotify(tables["notify"], &c))
	found.add(parseDashboard(tables["dashboard"], &c))
	found.add(parseAdmission(tables["admission"], &c))
	if err := found.err(); err != nil {
		return Config{}, err
	}
	return c, c.check()
}

// tablesOf is the configuration's tables by name, each known one present
// (empty when the file leaves it out), adding to found each section and key
// the parser does not know. Tables are visited in the order of the
// reference, so one file is refused with the same words on every run.
func tablesOf(data map[string]any, found *problems) map[string]table {
	var sections []string
	for name := range data {
		if _, ok := known[name]; !ok {
			sections = append(sections, name)
		}
	}
	if len(sections) > 0 {
		sort.Strings(sections)
		found.add(errorf("unknown sections: %s", quoteAll(sections)))
	}
	tables := map[string]table{}
	for _, name := range tableNames {
		raw, present := data[name]
		values, ok := raw.(map[string]any)
		if present && !ok {
			found.add(errorf("[%s] must be a table", name))
		}
		var unknown []string
		for key := range values {
			if !slices.Contains(known[name], key) {
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			found.add(errorf("unknown keys in [%s]: %s", name, quoteAll(unknown)))
		}
		// A section that is not a table is read as an empty one: its
		// problem is recorded, and the other tables are still checked.
		tables[name] = table{name, values}
	}
	return tables
}

// parseQueue reads [queue]: the branches and labels the queue works with,
// and how it orders, forms and lands batches.
func parseQueue(queue table, c *Config) error {
	var found problems
	found.add(text(queue, "base", &c.Base))
	found.add(text(queue, "label", &c.QueueLabel))
	found.add(text(queue, "hotfix_label", &c.HotfixLabel))
	found.add(text(queue, "freeze_label", &c.FreezeLabel))
	found.add(text(queue, "batch_branch_prefix", &c.BatchBranchPrefix))
	found.add(text(queue, "state_branch", &c.StateBranch))
	found.add(text(queue, "state_path", &c.StatePath))
	// A landing of the wrong type is reported once: the default it leaves
	// in place is a known style.
	landing := string(c.LandingStyle)
	found.add(text(queue, "landing", &landing))
	if style, err := domain.LandingStyleNamed(landing); err != nil {
		found.add(errorf("[queue] landing: %v", err))
	} else {
		c.LandingStyle = style
	}
	found.add(text(queue, "ordering", &c.Ordering))
	if _, err := domain.OrderingNamed(c.Ordering); err != nil {
		found.add(errorf("[queue] ordering: %v", err))
	}
	found.add(text(queue, "formation", &c.Formation))
	if _, err := domain.FormationNamed(c.Formation); err != nil {
		found.add(errorf("[queue] formation: %v", err))
	}
	found.add(queue.boolean("hotfix_preempts", &c.HotfixPreempts))
	found.add(queue.boolean("delete_head_branch", &c.DeleteHeadBranch))
	found.add(names(queue, "command_associations", &c.CommandAssociations))
	// GitHub reports an author's association in capitals.
	for i, association := range c.CommandAssociations {
		c.CommandAssociations[i] = strings.ToUpper(association)
		if !slices.Contains(authorAssociations, c.CommandAssociations[i]) {
			found.add(errorf("[queue] command_associations: %q is none of %s", c.CommandAssociations[i], joined(authorAssociations)))
		}
	}
	return found.err()
}

// parseCapacity reads [capacity]: how many batches are tested at once, and
// how large one may be.
func parseCapacity(capacity table, c *Config) error {
	var found problems
	found.add(capacity.positive("runner_concurrency", &c.RunnerConcurrency))
	found.add(capacity.positive("concurrent_batches", &c.ConcurrentBatches))
	found.add(capacity.positive("max_batch_size", &c.MaxBatchSize))
	return found.err()
}

// parseChecks reads [checks]: where the required checks come from, the
// workflows that produce them, and what a failed batch is given before it
// is bisected.
func parseChecks(checks table, c *Config) error {
	var found problems
	found.add(names(checks, "workflows", &c.CheckWorkflows))
	found.add(names(checks, "after_land_dispatch", &c.AfterLandingWorkflows))
	found.add(checks.boolean("optimistic", &c.OptimisticLanding))
	found.add(checks.count("pending_failure_depth", &c.PendingFailureDepth))
	found.add(checks.count("retries", &c.FailedCheckRetries))
	if c.FailedCheckRetries > MaxFailedCheckRetries {
		found.add(errorf("[checks] retries: %d reruns of a failed batch is too many to be about flakes; at most %d",
			c.FailedCheckRetries, MaxFailedCheckRetries))
	}
	found.add(names(checks, "second_stage_checks", &c.SecondStageChecks))
	found.add(names(checks, "second_stage_workflows", &c.SecondStageWorkflows))
	if (len(c.SecondStageChecks) == 0) != (len(c.SecondStageWorkflows) == 0) {
		found.add(errorf("[checks] second_stage_workflows and second_stage_checks go together: the workflows the queue dispatches, and the required checks they report"))
	}
	found.add(parseRequirements(checks, c))
	return found.err()
}

// parseRequirements reads where the required checks come from: sources and
// fallback, or required in their place. It runs after second_stage_checks
// is read, which required must hold.
func parseRequirements(checks table, c *Config) error {
	var found problems
	var sources, fallback, required []string
	found.add(checks.strs("sources", &sources))
	found.add(names(checks, "fallback", &fallback))
	found.add(names(checks, "required", &required))
	if sources != nil {
		c.RequirementSources = nil
		for _, source := range sources {
			if !slices.Contains(domain.RequirementSources, domain.RequirementSource(source)) {
				found.add(errorf("[checks] sources: unknown source %q; known: %s", source, joined(domain.RequirementSources)))
				continue
			}
			c.RequirementSources = append(c.RequirementSources, domain.RequirementSource(source))
		}
	}
	for _, name := range fallback {
		c.FallbackRequirements = append(c.FallbackRequirements, domain.CheckName(name))
	}
	found.add(requireExplicitly(c, required, sources != nil || fallback != nil))
	return found.err()
}

// parseDashboard reads [dashboard]: the issue the queue keeps up to date.
func parseDashboard(dashboard table, c *Config) error {
	var found problems
	found.add(dashboard.boolean("issue", &c.Dashboard))
	found.add(text(dashboard, "label", &c.DashboardLabel))
	return found.err()
}

// parseAdmission reads [admission]: the pull requests the queue refuses.
func parseAdmission(admission table, c *Config) error {
	var found problems
	var patterns []string
	found.add(admission.strs("reject_patterns", &patterns))
	for _, pattern := range patterns {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			found.add(errorf("[admission] reject_patterns: bad pattern %q: %v", pattern, err))
			continue
		}
		c.AdmissionRules = append(c.AdmissionRules, compiled)
	}
	return found.err()
}

// check refuses a configuration whose values, each well formed, cannot work
// together.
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
	case strings.HasPrefix(string(c.StateBranch), c.BatchBranchPrefix):
		return errorf("[queue] state_branch %q starts with batch_branch_prefix %q: the state branch must not "+
			"look like a batch branch, which the queue deletes when no batch owns it", c.StateBranch, c.BatchBranchPrefix)
	case c.StateBranch == "" || c.StatePath == "":
		return errorf("[queue] state_branch and state_path must not be empty")
	case c.StateBranch == c.Base:
		// The state is committed to its branch on every change, and each
		// commit on the base moves it under the batches in flight.
		return errorf("[queue] state_branch must not be the base: the state lives outside the base's history")
	case strings.HasPrefix(string(c.Base), c.BatchBranchPrefix):
		return errorf("[queue] base must not look like a batch branch")
	case len(c.CheckWorkflows) == 0:
		return errorf("[checks] workflows must name the workflows that produce required checks, " +
			"by file name in .github/workflows, like [\"ci.yml\"]")
	}
	return c.labelClashes()
}

// keyedLabel is a label and the key that sets it.
type keyedLabel struct {
	key   string
	label domain.LabelName
}

// labelClashes refuses a label that would mean two things at once: an
// isolate label that freezes the queue or marks the dashboard, and a
// priority level's label that queues, freezes or marks the dashboard, so
// that `/queue priority <level>` would do that instead. An isolate label
// that also queues is a choice (test every hotfix alone) and is let be.
func (c *Config) labelClashes() error {
	queue := keyedLabel{"[queue] label", c.QueueLabel}
	hotfix := keyedLabel{"[queue] hotfix_label", c.HotfixLabel}
	freeze := keyedLabel{"[queue] freeze_label", c.FreezeLabel}
	dashboard := keyedLabel{"[dashboard] label", c.DashboardLabel}
	var found problems
	differ := func(one keyedLabel, others ...keyedLabel) {
		for _, other := range others {
			if one.label.Is(other.label) {
				found.add(errorf("%s and %s are one label, %q: each must be a label of its own", one.key, other.key, string(one.label)))
			}
		}
	}
	if c.IsolateLabel != "" {
		differ(keyedLabel{"[batching] isolate_label", c.IsolateLabel}, freeze, dashboard)
	}
	for _, level := range slices.Sorted(maps.Keys(c.PriorityLevels)) {
		differ(keyedLabel{fmt.Sprintf("[priority] levels: %q", level), c.PriorityLabel(level)}, queue, hotfix, freeze, dashboard)
	}
	return found.err()
}

type table struct {
	name   string
	values map[string]any
}

// text reads a string into a field of any string type: a branch, a label,
// a plain string. It is a function because a method takes no type parameter.
func text[T ~string](t table, key string, into *T) error {
	raw, ok := t.values[key]
	if !ok {
		return nil
	}
	value, ok := raw.(string)
	if !ok {
		return errorf("[%s] %s must be a string, not %v", t.name, key, raw)
	}
	*into = T(value)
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

// positive reads a number that is at least 1. For these keys the Config's 0
// says the key is unset, so the file cannot say 0.
func (t table) positive(key string, into *int) error {
	return t.integer(key, into, 1, "a positive integer")
}

// count reads a number that may be 0: how many times to do a thing whose
// default is not to.
func (t table) count(key string, into *int) error {
	return t.integer(key, into, 0, "0 or a positive integer")
}

// integer reads a whole number no less than least, which kind describes.
func (t table) integer(key string, into *int, least int64, kind string) error {
	raw, ok := t.values[key]
	if !ok {
		return nil
	}
	value, ok := raw.(int64)
	if !ok || value < least {
		return errorf("[%s] %s must be %s, not %v", t.name, key, kind, raw)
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

// names reads a list of names, of any string type: workflows, checks,
// associations. A blank one names nothing, and what is waited on under it
// never comes, so it is refused.
func names[T ~string](t table, key string, into *[]T) error {
	var values []string
	if err := t.strs(key, &values); err != nil || values == nil {
		return err
	}
	named := make([]T, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return errorf("[%s] %s: a name is empty", t.name, key)
		}
		named = append(named, T(value))
	}
	*into = named
	return nil
}

// needsReason refuses a key that is set with no non-blank `<name>_reason`
// beside it.
func (t table) needsReason(key string) error {
	if _, ok := t.values[key]; !ok {
		return nil
	}
	reason, _ := t.values[key+reasonSuffix].(string)
	if strings.TrimSpace(reason) == "" {
		return errorf("[%s] %s needs %s saying why", t.name, key, key+reasonSuffix)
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

// wholeHours writes a duration of whole hours as the file would: 24h.
func wholeHours(d time.Duration) string { return fmt.Sprintf("%dh", d/time.Hour) }

// joined lists the values of a setting as an error names them: a, b, c.
func joined[T ~string](values []T) string {
	names := make([]string, len(values))
	for i, value := range values {
		names[i] = string(value)
	}
	return strings.Join(names, ", ")
}

// oneOf lists the values of a setting as its choices: "a", "b" or "c".
func oneOf[T ~string](values []T) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = fmt.Sprintf("%q", string(value))
	}
	if len(quoted) < 2 {
		return strings.Join(quoted, "")
	}
	last := len(quoted) - 1
	return strings.Join(quoted[:last], ", ") + " or " + quoted[last]
}

// parseBatching reads [batching]: how batches wait for more entries, adapt
// their size, and isolate pull requests.
func parseBatching(batching table, c *Config) error {
	var found problems
	var wait string
	if _, quoted := batching.values["wait"].(string); batching.values["wait"] != nil && !quoted {
		// A bare number is the likeliest mistake, and has no unit.
		found.add(errorf("[batching] wait must be a duration in quotes, like \"5m\", not %v", batching.values["wait"]))
	} else {
		found.add(text(batching, "wait", &wait))
	}
	if wait != "" {
		duration, err := time.ParseDuration(wait)
		switch {
		case err != nil:
			found.add(errorf("[batching] wait: %q is not a duration like \"5m\"", wait))
		case duration < 0 || duration > MaxBatchWait:
			found.add(errorf("[batching] wait: %s is not between 0 and %s", wait, wholeHours(MaxBatchWait)))
		default:
			c.BatchWait = duration
		}
	}
	ownChecks := c.OwnChecks
	found.add(text(batching, "own_checks", &ownChecks))
	if !slices.Contains(domain.OwnChecksPolicies, ownChecks) {
		found.add(errorf("[batching] own_checks: %q is not one of %s", string(ownChecks), oneOf(domain.OwnChecksPolicies)))
	} else {
		c.OwnChecks = ownChecks
	}
	found.add(batching.boolean("adaptive", &c.AdaptiveBatchSize))
	found.add(text(batching, "isolate_label", &c.IsolateLabel))
	found.add(batching.strs("isolate_paths", &c.IsolatePaths))
	for _, pattern := range c.IsolatePaths {
		if err := checkGlob(pattern); err != nil {
			found.add(errorf("[batching] isolate_paths: %v", err))
		}
	}
	return found.err()
}

// parsePriority reads [priority]: named levels, each a label.
func parsePriority(priority table, c *Config) error {
	var found problems
	found.add(text(priority, "label_prefix", &c.PriorityLabelPrefix))
	raw, ok := priority.values["levels"]
	if !ok {
		return found.err()
	}
	levels, isTable := raw.(map[string]any)
	if !isTable {
		found.add(errorf("[priority] levels must be a table of names to whole numbers, like { high = 2, low = -1 }"))
		return found.err()
	}
	c.PriorityLevels = map[string]int{}
	sorted := slices.Sorted(maps.Keys(levels))
	for i, name := range sorted {
		level, isInt := levels[name].(int64)
		switch {
		case !isInt:
			found.add(errorf("[priority] levels: %q must be a whole number", name))
		case strings.EqualFold(name, "none") || name == "" || strings.ContainsAny(name, " \t,"):
			found.add(errorf("[priority] levels: %q cannot name a level", name))
		case level < domain.MinPriorityLevel || level > domain.MaxPriorityLevel:
			found.add(errorf("[priority] levels: %q is %d, not between %d and %d",
				name, level, domain.MinPriorityLevel, domain.MaxPriorityLevel))
		default:
			c.PriorityLevels[name] = int(level)
		}
		// GitHub matches label names without regard to case, so these would
		// be one label.
		for _, earlier := range sorted[:i] {
			if strings.EqualFold(earlier, name) {
				found.add(errorf("[priority] levels: %q and %q name the same label", earlier, name))
			}
		}
	}
	return found.err()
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

// parseNotify reads [notify]: where the queue's events are sent, each
// destination named by the environment variable holding its URL.
func parseNotify(t table, c *Config) error {
	var found problems
	variable := func(key string, into *string) {
		if err := text(t, key, into); err != nil {
			found.add(err)
		} else if *into != "" && !variableName.MatchString(*into) {
			found.add(errorf("[notify] %s names the environment variable holding the secret, not the secret itself: "+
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
	found.add(names(t, "events", &c.NotifyEvents))
	for _, event := range c.NotifyEvents {
		if !slices.Contains(notify.EventKinds, event) {
			found.add(errorf("[notify] events: %q is none of %s", event, joined(notify.EventKinds)))
		}
	}
	if c.NotifySecret != "" && c.Notify[notify.Webhook] == "" {
		found.add(errorf("[notify] webhook_secret signs the webhook, so it needs webhook"))
	}
	if c.NotifyToken != "" && c.Notify[notify.Ntfy] == "" {
		found.add(errorf("[notify] ntfy_token needs ntfy"))
	}
	return found.err()
}

// parseLanes reads [lanes]: lanes by path globs, or a command that names
// them.
func parseLanes(lanes table, c *Config) error {
	var found problems
	found.add(text(lanes, "command", &c.LaneCommand))
	raw, ok := lanes.values["paths"]
	if !ok {
		return found.err()
	}
	if c.LaneCommand != "" {
		found.add(errorf("[lanes] has both paths and command; the command decides, so drop one"))
		return found.err()
	}
	paths, isTable := raw.(map[string]any)
	if !isTable {
		found.add(errorf(`[lanes] paths must be a table of lane names to globs, like { web = ["web/**"] }`))
		return found.err()
	}
	c.LanePaths = map[string][]string{}
	for _, name := range slices.Sorted(maps.Keys(paths)) {
		if name == "" || strings.ContainsAny(name, domain.LaneSeparator+" \t") {
			found.add(errorf("[lanes] paths: %q cannot name a lane", name))
			continue
		}
		var patterns []string
		if err := (table{"lanes", paths}).strs(name, &patterns); err != nil {
			found.add(errorf("[lanes] paths: %s must be a list of globs", name))
			continue
		}
		for _, pattern := range patterns {
			if err := checkGlob(pattern); err != nil {
				found.add(errorf("[lanes] paths: %s: %v", name, err))
			}
		}
		c.LanePaths[name] = patterns
	}
	return found.err()
}

// checkGlob refuses a glob path.Match would refuse in any segment.
func checkGlob(pattern string) error {
	for segment := range strings.SplitSeq(pattern, "/") {
		if _, err := path.Match(segment, ""); err != nil {
			return fmt.Errorf("bad pattern %q: %w", pattern, err)
		}
	}
	return nil
}
