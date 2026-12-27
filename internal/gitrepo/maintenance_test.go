package gitrepo_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Git tidies a clone in the background after a fetch or a merge, and that
// prunes a worktree another git is still making: a build then failed with
// "could not open '.git/worktrees/.../locked'". The race is rare, so this
// looks for the maintenance itself in git's trace of a build.
func TestABuildStartsNoMaintenanceOfTheClone(t *testing.T) {
	trace := filepath.Join(t.TempDir(), "trace")
	r, heads := fixture(t)
	t.Setenv("GIT_TRACE", trace)
	for _, landing := range []domain.LandingStyle{domain.SquashLanding, domain.MergeLanding} {
		result := buildLanding(t, r, landing, r.Base, false, candidate(1, heads, ""), candidate(2, heads, ""))
		if !slices.Equal(result.order, []int{1, 2}) {
			t.Fatalf("%s: order = %v, skipped %+v", landing, result.order, result.skipped)
		}
	}
	text, err := os.ReadFile(trace)
	if err != nil || !strings.Contains(string(text), "fetch") {
		t.Fatalf("the trace shows no fetch (%v), so it proves nothing", err)
	}
	for line := range strings.Lines(string(text)) {
		if strings.Contains(line, "maintenance run") || strings.Contains(line, "gc --auto") {
			t.Errorf("a build started maintenance: %s", line)
		}
	}
}
