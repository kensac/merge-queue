package config_test

import (
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/internal/config"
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
		"typo":        {checksSection + "[queue]\ntypo = 1\n", `unknown keys in [queue]: "typo"`},
		"section":     {checksSection + "[nonsense]\n", `unknown sections: "nonsense"`},
		"same labels": {checksSection + "[queue]\nlabel = \"x\"\nhotfix_label = \"x\"\n", "must differ"},
		"zero": {checksSection + "[capacity]\nrunner_concurrency = 0\nrunner_concurrency_reason = \"x\"\n",
			"positive integer"},
		"pattern":      {checksSection + "[admission]\nreject_patterns = [\"(\"]\n", "bad pattern"},
		"no workflows": {"[checks]\nworkflows = []\n", "[checks] workflows must name"},
		"type":         {checksSection + "[queue]\nbase = 1\n", "[queue] base must be a string"},
		"list type":    {"[checks]\nworkflows = \"ci.yml\"\n", "must be a list of strings"},
		"bool":         {checksSection + "[queue]\nhotfix_preempts = \"yes\"\n", "true or false"},
		"toml":         {"[checks\n", "not valid TOML"},
		"state branch": {checksSection + "[queue]\nstate_branch = \"merge-queue/batch-state\"\n", "batch branch"},
		"not a table":  {"queue = 1\n" + checksSection, "[queue] must be a table"},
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

func TestEveryProblemIsReportedAtOnce(t *testing.T) {
	t.Parallel()
	_, err := config.ParseTOML(checksSection + "[queue]\nbase = 1\nlabel = 2\n")
	if err == nil || !strings.Contains(err.Error(), "base") || !strings.Contains(err.Error(), "label") {
		t.Fatalf("err = %v", err)
	}
}
