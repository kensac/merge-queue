package config_test

import (
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

const checksSection = "[checks]\nworkflows = [\"ci.yml\"]\n"

func root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func TestTheExampleConfigurationLoads(t *testing.T) {
	t.Parallel()
	c, err := config.Load(filepath.Join(root(), "examples", "merge-queue.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Base != "main" || !slices.Equal(c.CheckWorkflows, []string{"ci.yml"}) || c.RunnerConcurrency != 20 {
		t.Fatalf("config = %+v", c)
	}
}

func TestTheSmallestConfigurationNamesItsCheckWorkflows(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection)
	if err != nil {
		t.Fatal(err)
	}
	want := config.Default()
	if c.QueueLabel != want.QueueLabel || c.StateBranch != want.StateBranch || !c.DeleteHeadBranch ||
		!slices.Equal(c.RequirementSources, want.RequirementSources) || c.MaxBatchSize != 0 || c.ConcurrentBatches != 0 {
		t.Fatalf("defaults were not applied: %+v", c)
	}
}

func TestABoundingNumberWithoutAReasonIsRefused(t *testing.T) {
	t.Parallel()
	_, err := config.ParseTOML(checksSection + "[capacity]\nmax_batch_size = 4\n")
	if err == nil || !strings.Contains(err.Error(), "max_batch_size_reason") {
		t.Fatalf("err = %v", err)
	}
	c, err := config.ParseTOML(checksSection + "[capacity]\nmax_batch_size = 4\nmax_batch_size_reason = \"why\"\n")
	if err != nil || c.MaxBatchSize != 4 {
		t.Fatalf("c = %+v, err = %v", c, err)
	}
}

func TestMalformedConfigurationIsRefusedWithAClearError(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ text, says string }{
		"typo":                        {checksSection + "[queue]\ntypo = 1\n", `unknown keys in [queue]: "typo"`},
		"section":                     {checksSection + "[nonsense]\n", `unknown sections: "nonsense"`},
		"same labels":                 {checksSection + "[queue]\nlabel = \"x\"\nhotfix_label = \"x\"\n", "must differ"},
		"same labels in another case": {checksSection + "[queue]\nlabel = \"Ready\"\nhotfix_label = \"ready\"\n", "must differ"},
		"zero": {checksSection + "[capacity]\nrunner_concurrency = 0\nrunner_concurrency_reason = \"x\"\n",
			"positive integer"},
		"pattern":              {checksSection + "[admission]\nreject_patterns = [\"(\"]\n", "bad pattern"},
		"no workflows":         {"[checks]\nworkflows = []\n", "[checks] workflows must name"},
		"type":                 {checksSection + "[queue]\nbase = 1\n", "[queue] base must be a string"},
		"list type":            {"[checks]\nworkflows = \"ci.yml\"\n", "must be a list of strings"},
		"bool":                 {checksSection + "[queue]\nhotfix_preempts = \"yes\"\n", "true or false"},
		"own checks":           {checksSection + "[batching]\nown_checks = \"skip\"\n", "[batching] own_checks: \"skip\" is not one of"},
		"toml":                 {"[checks\n", "not valid TOML"},
		"state branch":         {checksSection + "[queue]\nstate_branch = \"merge-queue/batch-state\"\n", "batch branch"},
		"not a table":          {"queue = 1\n" + checksSection, "[queue] must be a table"},
		"landing":              {checksSection + "[queue]\nlanding = \"rebase\"\n", "unknown landing style"},
		"wait reason":          {checksSection + "[batching]\nwait = \"5m\"\n", "wait needs wait_reason"},
		"wait":                 {checksSection + "[batching]\nwait = \"soon\"\nwait_reason = \"x\"\n", "not a duration"},
		"long wait":            {checksSection + "[batching]\nwait = \"48h\"\nwait_reason = \"x\"\n", "between 0 and 24h"},
		"levels":               {checksSection + "[priority]\nlevels = [\"high\"]\n", "must be a table"},
		"level":                {checksSection + "[priority]\nlevels = { high = \"2\" }\n", "must be a whole number"},
		"level too high":       {checksSection + "[priority]\nlevels = { high = 101 }\n", `"high" is 101, not between -100 and 100`},
		"level too low":        {checksSection + "[priority]\nlevels = { low = -101 }\n", `"low" is -101, not between -100 and 100`},
		"none level":           {checksSection + "[priority]\nlevels = { none = 2 }\n", "cannot name a level"},
		"None level":           {checksSection + "[priority]\nlevels = { None = 2 }\n", "cannot name a level"},
		"lanes both":           {checksSection + "[lanes]\ncommand = \"x\"\npaths = { web = [\"web/**\"] }\n", "both paths and command"},
		"lane name":            {checksSection + "[lanes]\npaths = { \"a+b\" = [\"x\"] }\n", "cannot name a lane"},
		"lane globs":           {checksSection + "[lanes]\npaths = { web = \"web/**\" }\n", "list of globs"},
		"lane glob":            {checksSection + "[lanes]\npaths = { web = [\"web/[\"] }\n", "bad pattern"},
		"retries":              {checksSection + "retries = 2\n", "retries needs retries_reason"},
		"many retries":         {checksSection + "retries = 9\nretries_reason = \"x\"\n", "at most 5"},
		"depth reason":         {checksSection + "pending_failure_depth = 2\n", "needs pending_failure_depth_reason"},
		"freeze label":         {checksSection + "[queue]\nfreeze_label = \"ready-to-merge\"\n", "freeze_label must be a label of its own"},
		"dashboard":            {checksSection + "[dashboard]\nlabel = \"merge-queue:freeze\"\n", "[dashboard] label must be a label of its own"},
		"notify url":           {checksSection + "[notify]\nslack = \"https://hooks.slack.com/services/T/B/x\"\n", "not the secret itself"},
		"notify event":         {checksSection + "[notify]\nslack = \"S\"\nevents = [\"landed\", \"lunch\"]\n", `"lunch" is none of`},
		"notify secret":        {checksSection + "[notify]\nwebhook_secret = \"S\"\n", "needs webhook"},
		"ntfy token":           {checksSection + "[notify]\nntfy_token = \"T\"\n", "needs ntfy"},
		"required and sources": {checksSection + "required = [\"ci\"]\nsources = [\"rulesets\"]\n", "drop them"},
		"required none":        {checksSection + "required = []\n", "at least one check"},
		"required stage": {checksSection + "required = [\"ci\"]\nsecond_stage_workflows = [\"e2e.yml\"]\nsecond_stage_checks = [\"e2e\"]\n",
			"e2e is not in required"},
		"second stage":        {checksSection + "second_stage_workflows = [\"e2e.yml\"]\n", "go together"},
		"glob":                {checksSection + "[batching]\nisolate_paths = [\"db/[\"]\n", "bad pattern"},
		"state on the base":   {checksSection + "[queue]\nstate_branch = \"main\"\n", "state_branch must not be the base"},
		"base a batch branch": {checksSection + "[queue]\nbase = \"merge-queue/batch-1\"\n", "base must not look like a batch branch"},
		"no prefix":           {checksSection + "[queue]\nbatch_branch_prefix = \"\"\n", "[queue] batch_branch_prefix must not be empty"},
		"negative retries":    {checksSection + "retries = -1\nretries_reason = \"x\"\n", "[checks] retries must be 0 or a positive integer, not -1"},
		"negative depth": {checksSection + "pending_failure_depth = -1\npending_failure_depth_reason = \"x\"\n",
			"[checks] pending_failure_depth must be 0 or a positive integer, not -1"},
		"zero batch size": {checksSection + "[capacity]\nmax_batch_size = 0\nmax_batch_size_reason = \"x\"\n",
			"[capacity] max_batch_size must be a positive integer, not 0"},
		"zero batches": {checksSection + "[capacity]\nconcurrent_batches = 0\nconcurrent_batches_reason = \"x\"\n",
			"[capacity] concurrent_batches must be a positive integer, not 0"},
		// The key is set, so it carries its reason, whatever its value.
		"zero retries, no reason": {checksSection + "retries = 0\n", "retries needs retries_reason"},
		"empty workflow":          {"[checks]\nworkflows = [\"\"]\n", "[checks] workflows: a name is empty"},
		"blank required":          {checksSection + "required = [\"ci\", \" \"]\n", "[checks] required: a name is empty"},
		"empty fallback":          {checksSection + "fallback = [\"\"]\n", "[checks] fallback: a name is empty"},
		"empty dispatch":          {checksSection + "after_land_dispatch = [\"\"]\n", "[checks] after_land_dispatch: a name is empty"},
		"empty second stage":      {checksSection + "second_stage_workflows = [\"\"]\nsecond_stage_checks = [\"\"]\n", "[checks] second_stage_checks: a name is empty"},
		"unknown association":     {checksSection + "[queue]\ncommand_associations = [\"maintainer\"]\n", `[queue] command_associations: "MAINTAINER" is none of`},
		"isolate and freeze": {checksSection + "[batching]\nisolate_label = \"Merge-Queue:Freeze\"\n",
			`[batching] isolate_label and [queue] freeze_label are one label, "Merge-Queue:Freeze"`},
		"isolate and dashboard": {checksSection + "[batching]\nisolate_label = \"merge-queue:dashboard\"\n",
			`[batching] isolate_label and [dashboard] label are one label`},
		"priority and freeze": {checksSection + "[priority]\nlabel_prefix = \"merge-queue:\"\nlevels = { freeze = 1 }\n",
			`[priority] levels: "freeze" and [queue] freeze_label are one label, "merge-queue:freeze"`},
		"priority and queue": {checksSection + "[priority]\nlabel_prefix = \"ready-to-\"\nlevels = { merge = 1 }\n",
			`[priority] levels: "merge" and [queue] label are one label`},
		"unknown source": {checksSection + "sources = [\"nowhere\"]\n", `unknown source "nowhere"; known: protection, branch, rulesets`},
		"no base":        {checksSection + "[queue]\nbase = \"\"\n", "[queue] base must name a branch"},
		"no label":       {checksSection + "[queue]\nlabel = \"\"\n", "label and hotfix_label must not be empty"},
		"no state path":  {checksSection + "[queue]\nstate_path = \"\"\n", "state_branch and state_path must not be empty"},
		"spaced level":   {checksSection + "[priority]\nlevels = { \"a b\" = 1 }\n", `"a b" cannot name a level`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := config.ParseTOML(tc.text)
			var configError *config.Error
			if !errors.As(err, &configError) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("err = %v, want one saying %q", err, tc.says)
			}
		})
	}
}

// GitHub reports an author's association in capitals, and commands.Authorised
// compares with what is loaded.
func TestCommandAssociationsAreLoadedInCapitals(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "[queue]\ncommand_associations = [\"member\", \"Owner\"]\n")
	if err != nil || !slices.Equal(c.CommandAssociations, []string{"MEMBER", "OWNER"}) {
		t.Fatalf("associations = %v, err = %v", c.CommandAssociations, err)
	}
}

// A typo in each of several tables is one edit to fix, and the same file is
// refused with the same words on every run.
func TestUnknownKeysInSeveralTablesAreAllReportedInAStableOrder(t *testing.T) {
	t.Parallel()
	text := "notify = 1\n[queue]\nx = 1\n[capacity]\nz = 1\ny = 1\n[lanes]\npaths = { b = 1, \"a+\" = [], c = 2 }\n"
	const want = `unknown keys in [queue]: "x"
unknown keys in [capacity]: "y", "z"
[notify] must be a table
[lanes] paths: "a+" cannot name a lane
[lanes] paths: b must be a list of globs
[lanes] paths: c must be a list of globs`
	for range 20 {
		_, err := config.ParseTOML(text)
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant\n%s", err, want)
		}
	}
}

// 0 is the documented default of both, so writing it out, as when turning
// reruns off and keeping the reason's line, loads.
func TestRetriesAndPendingFailureDepthMayBeZero(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "retries = 0\nretries_reason = \"off for now\"\n" +
		"pending_failure_depth = 0\npending_failure_depth_reason = \"off for now\"\n")
	if err != nil || c.FailedCheckRetries != 0 || c.PendingFailureDepth != 0 {
		t.Fatalf("retries = %d, depth = %d, err = %v", c.FailedCheckRetries, c.PendingFailureDepth, err)
	}
}

// Testing hotfixes alone is a choice, not a mistake: the isolate label may
// be a label that queues.
func TestTheIsolateLabelMayBeALabelThatQueues(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "[batching]\nisolate_label = \"ready-to-merge:hotfix\"\n")
	if err != nil || !c.IsolateLabel.Is(c.HotfixLabel) {
		t.Fatalf("isolate label = %q, err = %v", c.IsolateLabel, err)
	}
}

// An empty list is how commands are turned off for everyone.
func TestNoCommandAssociationsLoads(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "[queue]\ncommand_associations = []\n")
	if err != nil || len(c.CommandAssociations) != 0 {
		t.Fatalf("associations = %v, err = %v", c.CommandAssociations, err)
	}
}

func TestEveryProblemIsReportedAtOnce(t *testing.T) {
	t.Parallel()
	_, err := config.ParseTOML(checksSection + "[queue]\nbase = 1\nlabel = 2\n")
	if err == nil || !strings.Contains(err.Error(), "base") || !strings.Contains(err.Error(), "label") {
		t.Fatalf("err = %v", err)
	}
}

func TestBatchingIsConfigured(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + `[queue]
landing = "merge"
[batching]
wait = "3m"
wait_reason = "CI takes 20 minutes; three more minutes often doubles a batch"
adaptive = true
own_checks = "supersede"
isolate_label = "merge-queue:isolate"
isolate_paths = ["db/migrations/**"]
`)
	if err != nil {
		t.Fatal(err)
	}
	if c.LandingStyle != domain.MergeLanding || c.BatchWait != 3*time.Minute || !c.AdaptiveBatchSize ||
		c.OwnChecks != domain.OwnChecksSupersede ||
		c.IsolateLabel != "merge-queue:isolate" || !slices.Equal(c.IsolatePaths, []string{"db/migrations/**"}) {
		t.Fatalf("settings = %+v", c.Settings)
	}
}

func TestPriorityLevelsAreConfigured(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "[priority]\nlevels = { High = 2, low = -1 }\nlabel_prefix = \"p/\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.PriorityLevels) != 2 || c.PriorityLevels["High"] != 2 || c.PriorityLevels["low"] != -1 ||
		c.PriorityLabel("High") != "p/High" {
		t.Fatalf("levels = %v, prefix %q", c.PriorityLevels, c.PriorityLabelPrefix)
	}
}

// Level names are labels, which GitHub matches without regard to case, so
// two that differ only in case would be one label.
func TestPriorityLevelsDifferingOnlyInCaseAreRefused(t *testing.T) {
	t.Parallel()
	_, err := config.ParseTOML(checksSection + "[priority]\nlevels = { High = 5, high = -5 }\n")
	var configError *config.Error
	if !errors.As(err, &configError) || !strings.Contains(err.Error(), `"High" and "high" name the same label`) {
		t.Fatalf("err = %v", err)
	}
}

// Every key the reference marks as needing a reason is refused without one.
func TestEveryReasonedKeyNeedsItsReason(t *testing.T) {
	t.Parallel()
	for _, key := range config.Reference {
		if !key.Reasoned {
			continue
		}
		t.Run(key.Table+"."+key.Name, func(t *testing.T) {
			t.Parallel()
			value := "1"
			if key.Table == "batching" && key.Name == "wait" {
				value = `"5m"`
			}
			text := checksSection
			if key.Table != "checks" {
				text += "[" + key.Table + "]\n"
			}
			text += key.Name + " = " + value + "\n"
			_, err := config.ParseTOML(text)
			var configError *config.Error
			if !errors.As(err, &configError) || !strings.Contains(err.Error(), key.Name+"_reason") {
				t.Fatalf("err = %v, want one asking for %s_reason", err, key.Name)
			}
			if _, err := config.ParseTOML(text + key.Name + "_reason = \"why\"\n"); err != nil {
				t.Fatalf("with a reason, err = %v", err)
			}
		})
	}
}

func TestOptimisticLandingIsConfigured(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "optimistic = true\npending_failure_depth = 2\npending_failure_depth_reason = \"flaky e2e\"\n")
	if err != nil || !c.OptimisticLanding || c.PendingFailureDepth != 2 {
		t.Fatalf("settings = %+v, %v", c.Settings, err)
	}
}

func TestLanesAreConfigured(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "[lanes]\npaths = { web = [\"web/**\"], api = [\"api/**\", \"proto/**\"] }\n")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.LanePaths["api"], []string{"api/**", "proto/**"}) || len(c.LanePaths) != 2 {
		t.Fatalf("lanes = %v", c.LanePaths)
	}
	c, err = config.ParseTOML(checksSection + "[lanes]\ncommand = \"scripts/lanes\"\n")
	if err != nil || c.LaneCommand != "scripts/lanes" {
		t.Fatalf("command = %q, %v", c.LaneCommand, err)
	}
}

func TestNotificationsAreConfigured(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "[notify]\nslack = \"SLACK_URL\"\nwebhook = \"HOOK\"\nwebhook_secret = \"HOOK_SECRET\"\nevents = [\"landed\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Notify) != 2 || c.Notify[notify.Slack] != "SLACK_URL" || c.Notify[notify.Webhook] != "HOOK" ||
		c.NotifySecret != "HOOK_SECRET" || !slices.Equal(c.NotifyEvents, []string{"landed"}) {
		t.Fatalf("notify = %v %q %v", c.Notify, c.NotifySecret, c.NotifyEvents)
	}
}

func TestRequiredChecksReplaceReadingProtection(t *testing.T) {
	t.Parallel()
	c, err := config.ParseTOML(checksSection + "required = [\"test\", \"lint\"]\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.RequirementSources != nil || !slices.Equal(c.FallbackRequirements, []domain.CheckName{"test", "lint"}) {
		t.Fatalf("sources %v, requirements %v", c.RequirementSources, c.FallbackRequirements)
	}
}
