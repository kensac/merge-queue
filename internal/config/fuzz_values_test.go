package config_test

import (
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
)

// longestBatchWait is the longest [batching] wait the configuration takes.
const longestBatchWait = 24 * time.Hour

// FuzzParseTOML feeds the parser text, most of which is not TOML. This one
// feeds it values where the queue later trusts what was accepted: a glob it
// will match every changed path against, a lane name it will join with "+",
// a priority level that becomes a label, a wait and an admission pattern.
// Whatever loads, the planner can be built from and works as documented.
func FuzzParseValues(f *testing.F) {
	f.Add("web/**", "web", "high", int64(5), "5m", "(?i)wip")
	f.Add("[", "a+b", "none", int64(101), "-1s", "(")
	f.Add("a/[b-/c", "a b", "HIGH", int64(-100), "24h", "")
	f.Add(`**/\`, "", "a,b", int64(-101), "24h1ns", `\`)
	f.Add("", "x", "", int64(0), "", "x")
	f.Fuzz(func(t *testing.T, glob, lane, level string, priority int64, wait, reject string) {
		if lane == "other" {
			t.Skip("the lane this test adds")
		}
		c, err := config.Parse(map[string]any{
			"checks":    map[string]any{"workflows": []any{"ci.yml"}},
			"batching":  map[string]any{"isolate_paths": []any{glob}, "wait": wait, "wait_reason": "to share CI runs"},
			"lanes":     map[string]any{"paths": map[string]any{lane: []any{glob}, "other": []any{"**"}}},
			"priority":  map[string]any{"levels": map[string]any{level: priority}},
			"admission": map[string]any{"reject_patterns": []any{reject}},
		})
		if err != nil {
			return
		}
		if _, err := domain.NewPlanner(c.Settings); err != nil {
			t.Fatalf("a configuration loaded that no planner can be built from: %v", err)
		}
		for _, segment := range strings.Split(glob, "/") {
			if _, err := path.Match(segment, ""); err != nil {
				t.Fatalf("the glob %q loaded, and %q in it can match nothing: %v", glob, segment, err)
			}
		}
		if !slices.Equal(c.IsolatePaths, []string{glob}) || !slices.Equal(c.LanePaths[lane], []string{glob}) {
			t.Fatalf("the glob %q was read as %q and %q", glob, c.IsolatePaths, c.LanePaths[lane])
		}
		// Every pull request is in the lane "other"; one in both must be in
		// a lane that names exactly the two.
		both := c.LaneOf(&domain.PullRequest{ChangedFiles: []string{"a/b", "c", ""}})
		if names := strings.Split(string(both), "+"); !slices.Contains(names, "other") || len(names) > 2 ||
			(len(names) == 2 && !slices.Contains(names, lane)) {
			t.Fatalf("with a lane named %q a pull request is in %q", lane, both)
		}
		if c.BatchWait < 0 || c.BatchWait > longestBatchWait {
			t.Fatalf("[batching] wait = %q loaded as %s", wait, c.BatchWait)
		}
		if got, known := c.PriorityLevels[level]; !known || int64(got) != priority || got >= domain.UrgentPriority {
			t.Fatalf("the level %q = %d loaded as %v", level, priority, c.PriorityLevels)
		}
		labelled := &domain.PullRequest{Labels: []domain.LabelName{c.PriorityLabel(level)}}
		if got := c.PriorityOf(labelled); int64(got) != priority {
			t.Fatalf("a pull request labelled %q has priority %d, want %d", c.PriorityLabel(level), got, priority)
		}
		if len(c.AdmissionRules) != 1 || c.AdmissionRules[0].String() != reject {
			t.Fatalf("the admission pattern %q loaded as %v", reject, c.AdmissionRules)
		}
	})
}
