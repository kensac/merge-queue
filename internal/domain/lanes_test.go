package domain_test

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// Changed files cost a request for each pull request, so they are read only
// when a setting decides by them.
func TestChangedFilesAreNeededOnlyByTheSettingsThatDecideByThem(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		settings domain.Settings
		needed   bool
	}{
		"nothing":         {domain.Settings{}, false},
		"[isolate] paths": {domain.Settings{IsolatePaths: []string{"db/**"}}, true},
		"[lanes] paths":   {domain.Settings{LanePaths: map[string][]string{"web": {"web/**"}}}, true},
		"[lanes] command": {domain.Settings{LaneCommand: "tools/lanes"}, true},
	} {
		if got := tc.settings.NeedsChangedFiles(); got != tc.needed {
			t.Errorf("%s: NeedsChangedFiles() = %v, want %v", name, got, tc.needed)
		}
	}
}
