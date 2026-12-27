package config

// The kinds of value a key takes, as the reference names them.
const (
	typeString   = "string"
	typeBoolean  = "true or false"
	typeInteger  = "whole number"
	typeStrings  = "list of strings"
	typeDuration = "string, a duration"
	typeTable    = "inline table"
)

// Goal is one thing a user wants of the queue. The reference groups the keys
// by goal, since that, and not the key's table, is what someone arrives
// knowing.
type Goal struct {
	Title, Intro string
	Keys         []Usage
}

// Usage shows how one key is written.
type Usage struct {
	Table, Name string
	Type        string
	// Example sets the key, as a line of its table.
	Example string
	// Reason is the example's `<name>_reason`, for a key that needs one.
	Reason string
	// With names a key of the same table the example is refused without.
	With string
}

// Goals is every key by what it is for, in the order of the reference. A test
// fails on a key of Reference that is not here exactly once, and on an
// example the parser refuses.
var Goals = []Goal{
	{
		"Say which checks judge a batch",
		"`workflows` is the one key every configuration sets. The required checks themselves are read from GitHub " +
			"unless you list them.",
		[]Usage{
			{"checks", "workflows", typeStrings, `workflows = ["ci.yml"]`, "", ""},
			{"checks", "required", typeStrings, `required = ["test", "lint"]`, "", ""},
			{"checks", "sources", typeStrings, `sources = ["rulesets"]`, "", ""},
			{"checks", "fallback", typeStrings, `fallback = ["test"]`, "", ""},
		},
	},
	{
		"Name the base branch, the labels and who may comment",
		"The calling workflow's `if:` filters name `label` and `hotfix_label` too, so rename them in both; the " +
			"action's setup check fails the run when they disagree.",
		[]Usage{
			{"queue", "base", typeString, `base = "trunk"`, "", ""},
			{"queue", "label", typeString, `label = "queue"`, "", ""},
			{"queue", "hotfix_label", typeString, `hotfix_label = "queue:hotfix"`, "", ""},
			{"queue", "freeze_label", typeString, `freeze_label = "queue:freeze"`, "", ""},
			{"queue", "command_associations", typeStrings, `command_associations = ["OWNER", "MEMBER"]`, "", ""},
		},
	},
	{
		"Choose how a pull request lands",
		"",
		[]Usage{
			{"queue", "landing", typeString, `landing = "merge"`, "", ""},
			{"queue", "delete_head_branch", typeBoolean, `delete_head_branch = false`, "", ""},
			{"checks", "after_land_dispatch", typeStrings, `after_land_dispatch = ["deploy.yml"]`, "", ""},
			{"admission", "reject_patterns", typeStrings, `reject_patterns = ["(?im)^co-authored-by:"]`, "", ""},
		},
	},
	{
		"Let some pull requests go first",
		"A hotfix needs no key: its label puts a pull request ahead of every priority.",
		[]Usage{
			{"priority", "levels", typeTable, `levels = { high = 10, low = -10 }`, "", ""},
			{"priority", "label_prefix", typeString, `label_prefix = "p:"`, "", ""},
			{"queue", "hotfix_preempts", typeBoolean, `hotfix_preempts = true`, "", ""},
			{"queue", "ordering", typeString, `ordering = "fifo"`, "", ""},
		},
	},
	{
		"Size the batches, and how many test at once",
		"Unset, a batch takes every ready pull request, and the queue tests as many batches at once as the " +
			"runners have room for.",
		[]Usage{
			{"queue", "formation", typeString, `formation = "single"`, "", ""},
			{"capacity", "max_batch_size", typeInteger, `max_batch_size = 8`,
				"a failed batch of 8 is bisected in three more rounds, as long as we will wait", ""},
			{"capacity", "runner_concurrency", typeInteger, `runner_concurrency = 40`,
				"the Pro plan runs 40 jobs at once", ""},
			{"capacity", "concurrent_batches", typeInteger, `concurrent_batches = 2`,
				"the preview environment the checks deploy to holds two builds", ""},
			{"batching", "wait", typeDuration, `wait = "5m"`,
				"CI takes 20 minutes; five more often doubles a batch", ""},
			{"batching", "own_checks", typeString, `own_checks = "supersede"`, "", ""},
			{"batching", "adaptive", typeBoolean, `adaptive = true`, "", ""},
			{"batching", "isolate_label", typeString, `isolate_label = "merge-queue:isolate"`, "", ""},
			{"batching", "isolate_paths", typeStrings, `isolate_paths = ["db/migrations/**"]`, "", ""},
		},
	},
	{
		"Keep unrelated pull requests apart",
		"For a monorepo: a batch holds one lane's pull requests, so a failure is bisected among them only.",
		[]Usage{
			{"lanes", "paths", typeTable, `paths = { web = ["web/**"], api = ["api/**", "proto/**"] }`, "", ""},
			{"lanes", "command", typeString, `command = "scripts/merge-queue-lanes"`, "", ""},
		},
	},
	{
		"Live with flaky or expensive checks",
		"",
		[]Usage{
			{"checks", "retries", typeInteger, `retries = 1`,
				"the browser tests time out about once a week; one rerun clears it", ""},
			{"checks", "pending_failure_depth", typeInteger, `pending_failure_depth = 1`,
				"a batch behind a flaky one passes more often than not", ""},
			{"checks", "optimistic", typeBoolean, `optimistic = true`, "", ""},
			{"checks", "second_stage_workflows", typeStrings, `second_stage_workflows = ["e2e.yml"]`, "", "second_stage_checks"},
			{"checks", "second_stage_checks", typeStrings, `second_stage_checks = ["e2e"]`, "", "second_stage_workflows"},
		},
	},
	{
		"See what the queue is doing",
		"Each `[notify]` value names the environment variable holding a URL or secret, never the secret itself: " +
			"set the variable on the action's step in the reconcile job from a repository secret. The calling " +
			"workflow filters the dashboard's edits by its `label`, so rename that in both.",
		[]Usage{
			{"dashboard", "issue", typeBoolean, `issue = true`, "", ""},
			{"dashboard", "label", typeString, `label = "queue:dashboard"`, "", ""},
			{"notify", "slack", typeString, `slack = "MERGE_QUEUE_SLACK_URL"`, "", ""},
			{"notify", "discord", typeString, `discord = "MERGE_QUEUE_DISCORD_URL"`, "", ""},
			{"notify", "ntfy", typeString, `ntfy = "MERGE_QUEUE_NTFY_URL"`, "", ""},
			{"notify", "ntfy_token", typeString, `ntfy_token = "MERGE_QUEUE_NTFY_TOKEN"`, "", "ntfy"},
			{"notify", "webhook", typeString, `webhook = "MERGE_QUEUE_WEBHOOK_URL"`, "", ""},
			{"notify", "webhook_secret", typeString, `webhook_secret = "MERGE_QUEUE_WEBHOOK_SECRET"`, "", "webhook"},
			{"notify", "events", typeStrings, `events = ["landed", "evicted"]`, "", ""},
		},
	},
	{
		"Move what the queue keeps in the repository",
		"The defaults suit unless a branch of yours already has one of these names. The calling workflow's `if:` " +
			"filters name `batch_branch_prefix` too, so rename it in both.",
		[]Usage{
			{"queue", "batch_branch_prefix", typeString, `batch_branch_prefix = "queue/batch-"`, "", ""},
			{"queue", "state_branch", typeString, `state_branch = "queue/state"`, "", ""},
			{"queue", "state_path", typeString, `state_path = "queue.json"`, "", ""},
		},
	},
}

// Recipe is a complete configuration for one common setup, in
// examples/recipes.
type Recipe struct{ File, For string }

// RecipesDir is where the recipes are, from the repository's root.
const RecipesDir = "examples/recipes"

// Recipes is every recipe, in the order of the reference. A test fails on a
// file of RecipesDir that is not here, and on one the parser refuses.
var Recipes = []Recipe{
	{"minimal.toml", "The smallest configuration: the one required key."},
	{"no-branch-protection.toml", "A repository with no branch protection: the required checks, listed."},
	{"monorepo-lanes.toml", "A monorepo: lanes by path, and paths tested alone."},
	{"hotfix-and-priorities.toml", "Hotfixes that go first, and named priorities."},
	{"stacks.toml", "Stacked pull requests, landed in order."},
	{"flaky-checks.toml", "Flaky checks: rerun before bisecting."},
	{"notifications.toml", "Slack, Discord, ntfy or a webhook told what landed and what was evicted."},
}

// Refusals are mistakes the reference shows the queue's answer to. The
// answers are the parser's own, so they are what a user reads.
var Refusals = []struct{ Mistake, Text string }{
	{"A misspelt key", "[checks]\nworkflow = [\"ci.yml\"]\n"},
	{"A key under the wrong table", "[checks]\nworkflows = [\"ci.yml\"]\n\n[queue]\nmax_batch_size = 8\n"},
	{"A number with no reason", "[checks]\nworkflows = [\"ci.yml\"]\nretries = 1\n"},
	{"A value that is not one of the choices", "[checks]\nworkflows = [\"ci.yml\"]\n\n[queue]\nlanding = \"rebase\"\n"},
}
