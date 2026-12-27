package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Any text either loads into a configuration that keeps the queue's
// promises, or is refused with an error: never a panic, never a
// configuration that would mistake the state branch or the base for a batch,
// keep its state on the base, or judge by no workflow.
func FuzzParseTOML(f *testing.F) {
	f.Add(checksSection)
	f.Add(checksSection + "[queue]\nlabel = \"a\"\nhotfix_label = \"a\"\n")
	f.Add(checksSection + "[capacity]\nmax_batch_size = 4\nmax_batch_size_reason = \"why\"\n")
	f.Add(checksSection + "[admission]\nreject_patterns = [\"(?i)x\", \"(\"]\n")
	f.Add("[queue]\nbase = 1\n")
	f.Add("[checks]\nworkflows = [\"\"]\n")
	f.Add(checksSection + "[queue]\nstate_branch = \"main\"\n")
	f.Fuzz(func(t *testing.T, text string) {
		c, err := config.ParseTOML(text)
		if err != nil {
			return
		}
		if c.QueueLabel.Is(c.HotfixLabel) || c.Base == "" || len(c.CheckWorkflows) == 0 {
			t.Fatalf("an unsafe configuration loaded: %+v", c)
		}
		if slices.ContainsFunc(c.CheckWorkflows, func(name string) bool { return strings.TrimSpace(name) == "" }) {
			t.Fatalf("a workflow with no name judges nothing: %+v", c)
		}
		if c.QueueLabel == "" || c.HotfixLabel == "" || c.FreezeLabel == "" || c.DashboardLabel == "" {
			t.Fatalf("a label is empty: %+v", c)
		}
		if strings.HasPrefix(string(c.StateBranch), c.BatchBranchPrefix) || strings.HasPrefix(string(c.Base), c.BatchBranchPrefix) {
			t.Fatalf("the state branch or the base looks like a batch: %+v", c)
		}
		if c.StateBranch == c.Base {
			t.Fatalf("the state would be committed to the base: %+v", c)
		}
		if c.RunnerConcurrency < 1 || c.MaxBatchSize < 0 || c.ConcurrentBatches < 0 {
			t.Fatalf("a bound is not positive: %+v", c)
		}
		if c.FailedCheckRetries < 0 || c.FailedCheckRetries > config.MaxFailedCheckRetries ||
			c.PendingFailureDepth < 0 || c.BatchWait < 0 || c.BatchWait > config.MaxBatchWait {
			t.Fatalf("a number is outside its bounds: %+v", c)
		}
		for name, level := range c.PriorityLevels {
			if level < domain.MinPriorityLevel || level > domain.MaxPriorityLevel {
				t.Fatalf("priority level %s is %d, which could pass for a hotfix", name, level)
			}
		}
	})
}
