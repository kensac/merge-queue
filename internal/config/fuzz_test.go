package config_test

import (
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
)

// Any text either loads into a configuration that keeps the queue's
// promises, or is refused with an error: never a panic, never a
// configuration that would mistake the state branch for a batch or judge by
// no workflow.
func FuzzParseTOML(f *testing.F) {
	f.Add(checksSection)
	f.Add(checksSection + "[queue]\nlabel = \"a\"\nhotfix_label = \"a\"\n")
	f.Add(checksSection + "[capacity]\nmax_batch_size = 4\nmax_batch_size_reason = \"why\"\n")
	f.Add(checksSection + "[admission]\nreject_patterns = [\"(?i)x\", \"(\"]\n")
	f.Add("[queue]\nbase = 1\n")
	f.Fuzz(func(t *testing.T, text string) {
		c, err := config.ParseTOML(text)
		if err != nil {
			return
		}
		if c.QueueLabel.Is(c.HotfixLabel) || c.Base == "" || len(c.CheckWorkflows) == 0 {
			t.Fatalf("an unsafe configuration loaded: %+v", c)
		}
		if c.QueueLabel == "" || c.HotfixLabel == "" || c.FreezeLabel == "" || c.DashboardLabel == "" {
			t.Fatalf("a label is empty: %+v", c)
		}
		if strings.HasPrefix(string(c.StateBranch), c.BatchBranchPrefix) {
			t.Fatalf("the state branch looks like a batch: %+v", c)
		}
		if c.RunnerConcurrency < 1 || c.MaxBatchSize < 0 || c.ConcurrentBatches < 0 {
			t.Fatalf("a bound is not positive: %+v", c)
		}
	})
}
