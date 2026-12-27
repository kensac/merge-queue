package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/config"
	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/notify"
)

// The reference groups keys by goal: every key is under exactly one, and a
// key that needs a reason shows one.
func TestEveryKeyIsUnderOneGoal(t *testing.T) {
	t.Parallel()
	shown := map[string]int{}
	reasons := map[string]bool{}
	for _, goal := range config.Goals {
		for _, usage := range goal.Keys {
			name := usage.Table + "." + usage.Name
			shown[name]++
			reasons[name] = usage.Reason != ""
			if usage.Type == "" || !strings.HasPrefix(usage.Example, usage.Name+" = ") {
				t.Errorf("%s: type %q, example %q; want a type and an example setting it", name, usage.Type, usage.Example)
			}
		}
	}
	for _, key := range config.Reference {
		name := key.Table + "." + key.Name
		if shown[name] != 1 {
			t.Errorf("%s is under %d goals in internal/config/guide.go, want 1", name, shown[name])
		}
		if reasons[name] != key.Reasoned {
			t.Errorf("%s: its example has a reason: %v; it needs one: %v", name, reasons[name], key.Reasoned)
		}
		delete(shown, name)
	}
	for name := range shown {
		t.Errorf("%s is under a goal and not in Reference", name)
	}
}

// Every example in the reference is a line the parser accepts, with the key
// it says it goes with.
func TestEveryExampleInTheReferenceLoads(t *testing.T) {
	t.Parallel()
	examples := map[string]config.Usage{}
	for _, goal := range config.Goals {
		for _, usage := range goal.Keys {
			examples[usage.Table+"."+usage.Name] = usage
		}
	}
	for name, usage := range examples {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lines := map[string][]string{"checks": {`workflows = ["ci.yml"]`}}
			if name == "checks.workflows" {
				lines["checks"] = nil
			}
			lines[usage.Table] = append(lines[usage.Table], usage.Example)
			if usage.Reason != "" {
				lines[usage.Table] = append(lines[usage.Table], usage.Name+`_reason = "`+usage.Reason+`"`)
			}
			if usage.With != "" {
				lines[usage.Table] = append(lines[usage.Table], examples[usage.Table+"."+usage.With].Example)
			}
			var text strings.Builder
			for table, under := range lines {
				text.WriteString("[" + table + "]\n" + strings.Join(under, "\n") + "\n")
			}
			if _, err := config.ParseTOML(text.String()); err != nil {
				t.Fatalf("%s\nis refused: %v", text.String(), err)
			}
			if usage.With == "" {
				return
			}
			// The key it goes with is needed: without it the example is refused.
			without := strings.Replace(text.String(), examples[usage.Table+"."+usage.With].Example+"\n", "", 1)
			if _, err := config.ParseTOML(without); err == nil {
				t.Fatalf("%s loads without %s, which the reference says it needs", name, usage.With)
			}
		})
	}
}

// The mistakes the reference shows are refused, each in one line that fits a
// table cell.
func TestTheReferenceShowsRealRefusals(t *testing.T) {
	t.Parallel()
	for _, refusal := range config.Refusals {
		_, err := config.ParseTOML(refusal.Text)
		var configError *config.Error
		if !errors.As(err, &configError) || strings.ContainsAny(err.Error(), "\n|`") {
			t.Errorf("%s: err = %v, want one line", refusal.Mistake, err)
		}
	}
}

// recipes is what each recipe must configure, by file: a recipe that loads
// and does not do what its name says is as rotten as one that does not load.
var recipes = map[string]func(c *config.Config) bool{
	"minimal.toml": func(c *config.Config) bool {
		want := config.Default()
		return c.Settings.Base == want.Base && c.QueueLabel == want.QueueLabel && c.LandingStyle == want.LandingStyle &&
			slices.Equal(c.RequirementSources, want.RequirementSources) && len(c.Notify) == 0 && len(c.LanePaths) == 0
	},
	"no-branch-protection.toml": func(c *config.Config) bool {
		return c.RequirementSources == nil && slices.Equal(c.FallbackRequirements, []domain.CheckName{"test", "lint"})
	},
	"monorepo-lanes.toml": func(c *config.Config) bool {
		return len(c.LanePaths) == 3 && slices.Equal(c.LanePaths["api"], []string{"api/**", "proto/**"}) &&
			slices.Equal(c.IsolatePaths, []string{"db/migrations/**"})
	},
	"hotfix-and-priorities.toml": func(c *config.Config) bool {
		return c.HotfixPreempts && c.PriorityLevels["high"] > 0 && c.PriorityLevels["low"] < 0 &&
			c.PriorityLabel("high") == "priority:high"
	},
	"stacks.toml": func(c *config.Config) bool {
		return c.LandingStyle == domain.SquashLanding && c.DeleteHeadBranch
	},
	"flaky-checks.toml": func(c *config.Config) bool {
		return c.FailedCheckRetries == 1 && c.PendingFailureDepth == 1
	},
	"notifications.toml": func(c *config.Config) bool {
		return c.Notify[notify.Slack] == "MERGE_QUEUE_SLACK_URL" &&
			slices.Equal(c.NotifyEvents, []string{notify.Landed, notify.Evicted})
	},
}

func TestEveryRecipeLoadsAndDoesWhatItSays(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(root(), filepath.FromSlash(config.RecipesDir))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files, listed []string
	for _, entry := range entries {
		files = append(files, entry.Name())
	}
	for _, recipe := range config.Recipes {
		listed = append(listed, recipe.File)
	}
	slices.Sort(listed)
	if !slices.Equal(files, listed) {
		t.Fatalf("%s holds %v; config.Recipes lists %v", config.RecipesDir, files, listed)
	}
	for _, file := range files {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			c, err := config.Load(filepath.Join(dir, file))
			if err != nil {
				t.Fatal(err)
			}
			does, known := recipes[file]
			if !known {
				t.Fatalf("no check of what %s configures", file)
			}
			if !does(&c) || !slices.Equal(c.CheckWorkflows, []string{"ci.yml"}) || c.BatchWait != 0 {
				t.Fatalf("%s does not configure what it says: %+v", file, c)
			}
			text, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(text), config.DefaultPath) {
				t.Errorf("%s does not say where to copy it: %s", file, config.DefaultPath)
			}
			for _, name := range undocumentedKeys(string(text)) {
				t.Errorf("%s names %s, which the parser does not know", file, name)
			}
		})
	}
}

// A first run with no configuration says what to create, and still reports
// the missing file as one.
func TestAMissingConfigurationSaysWhatToCreate(t *testing.T) {
	t.Parallel()
	_, err := config.Load(filepath.Join(t.TempDir(), "merge-queue.toml"))
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "[checks] workflows") ||
		!strings.Contains(err.Error(), "examples/recipes/minimal.toml") {
		t.Fatalf("err = %v", err)
	}
}
