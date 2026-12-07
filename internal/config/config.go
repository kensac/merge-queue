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
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// DefaultPath is where the configuration lives in the calling repository.
const DefaultPath = ".github/merge-queue.toml"

// Error is a configuration the queue refuses to run with.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errorf(format string, args ...any) error {
	return &Error{fmt.Sprintf(format, args...)}
}

// Config is the queue's configuration.
type Config struct {
	Base              string
	Label             string
	HotfixLabel       string
	BatchBranchPrefix string
	StateBranch       string
	StatePath         string
	Ordering          string
	Formation         string
	HotfixPreempts    bool
	DeleteHeadBranch  bool
	// Comment commands are honoured from these author associations only.
	CommandAssociations []string

	// RunnerConcurrency is the plan's concurrent-job limit. The number of
	// batches tested at once is derived from it and the measured jobs per CI
	// run, unless ConcurrentBatches overrides it with a reason.
	RunnerConcurrency int
	ConcurrentBatches int // 0: measured
	MaxBatchSize      int // 0: unbounded

	CheckSources   []string
	FallbackChecks []string
	// The workflows that produce the required checks. No default: they are
	// the repository's own, and a batch is judged by nothing else.
	CheckWorkflows     []string
	AfterLandWorkflows []string

	RejectPatterns []*regexp.Regexp
}

// Default is the configuration every key falls back to.
func Default() Config {
	return Config{
		Base:                "main",
		Label:               "ready-to-merge",
		HotfixLabel:         "ready-to-merge:hotfix",
		BatchBranchPrefix:   "merge-queue/batch-",
		StateBranch:         "merge-queue/state",
		StatePath:           "state.json",
		Ordering:            "priority-fifo",
		Formation:           "greedy",
		DeleteHeadBranch:    true,
		CommandAssociations: []string{"OWNER", "MEMBER", "COLLABORATOR"},
		RunnerConcurrency:   20,
		CheckSources:        []string{"protection", "branch", "rulesets"},
	}
}

// Labels are the labels that enqueue a pull request.
func (c *Config) Labels() []string { return []string{c.Label, c.HotfixLabel} }

// reasoned are the settings that bound behaviour with a number: each needs
// `<name>_reason`.
var reasoned = []string{"runner_concurrency", "concurrent_batches", "max_batch_size"}

var known = map[string][]string{
	"queue": {
		"base", "label", "hotfix_label", "batch_branch_prefix", "state_branch", "state_path",
		"ordering", "formation", "hotfix_preempts", "delete_head_branch", "command_associations",
	},
	"capacity": {
		"runner_concurrency", "runner_concurrency_reason",
		"concurrent_batches", "concurrent_batches_reason",
		"max_batch_size", "max_batch_size_reason",
	},
	"checks":    {"sources", "fallback", "workflows", "after_land_dispatch"},
	"admission": {"reject_patterns"},
}

// Load reads and checks the configuration file.
func Load(path string) (Config, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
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
		return Config{}, errorf("unknown sections: %s", quoteAll(sections))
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
			return Config{}, errorf("unknown keys in [%s]: %s", name, quoteAll(unknown))
		}
		tables[name] = table{name, values}
	}
	c := Default()
	queue, capacity, checks, admission := tables["queue"], tables["capacity"], tables["checks"], tables["admission"]
	var errs []error
	collect := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	collect(queue.str("base", &c.Base))
	collect(queue.str("label", &c.Label))
	collect(queue.str("hotfix_label", &c.HotfixLabel))
	collect(queue.str("batch_branch_prefix", &c.BatchBranchPrefix))
	collect(queue.str("state_branch", &c.StateBranch))
	collect(queue.str("state_path", &c.StatePath))
	collect(queue.str("ordering", &c.Ordering))
	collect(queue.str("formation", &c.Formation))
	collect(queue.boolean("hotfix_preempts", &c.HotfixPreempts))
	collect(queue.boolean("delete_head_branch", &c.DeleteHeadBranch))
	collect(queue.strs("command_associations", &c.CommandAssociations))
	for _, name := range reasoned {
		collect(capacity.reasonedInt(name))
	}
	collect(capacity.integer("runner_concurrency", &c.RunnerConcurrency))
	collect(capacity.integer("concurrent_batches", &c.ConcurrentBatches))
	collect(capacity.integer("max_batch_size", &c.MaxBatchSize))
	collect(checks.strs("sources", &c.CheckSources))
	collect(checks.strs("fallback", &c.FallbackChecks))
	collect(checks.strs("workflows", &c.CheckWorkflows))
	collect(checks.strs("after_land_dispatch", &c.AfterLandWorkflows))
	var patterns []string
	collect(admission.strs("reject_patterns", &patterns))
	for _, pattern := range patterns {
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			collect(errorf("[admission] reject_patterns: bad pattern %q: %v", pattern, err))
			continue
		}
		c.RejectPatterns = append(c.RejectPatterns, compiled)
	}
	for i, association := range c.CommandAssociations {
		c.CommandAssociations[i] = strings.ToUpper(association)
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
	case c.Label == "" || c.HotfixLabel == "":
		return errorf("[queue] label and hotfix_label must not be empty")
	case c.Label == c.HotfixLabel:
		return errorf("the queue and hotfix labels must differ")
	case c.BatchBranchPrefix == "" || strings.HasPrefix(c.StateBranch, c.BatchBranchPrefix):
		return errorf("the state branch must not look like a batch branch")
	case c.StateBranch == "" || c.StatePath == "":
		return errorf("[queue] state_branch and state_path must not be empty")
	case len(c.CheckWorkflows) == 0:
		return errorf("[checks] workflows must name the workflows that produce required checks")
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

// reasonedInt refuses a bounding number with no `<name>_reason` beside it.
func (t table) reasonedInt(key string) error {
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
