package status_test

import (
	"os"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/internal/engine"
	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/status"
)

// The golden files are what the Python implementation (v1.x) wrote for the
// same views. The queue rewrites a comment only when its text's digest
// changes, so matching them byte for byte means switching implementations
// rewrites no comment.
func TestCommentsMatchTheirGoldenText(t *testing.T) {
	batch := &model.Batch{ID: 4, Branch: "merge-queue/batch-4", Base: strings.Repeat("a", 40),
		Head: strings.Repeat("b", 40), PRs: []int{3, 9},
		Commits: map[int]string{3: strings.Repeat("c", 40), 9: strings.Repeat("d", 40)}}
	waiting := model.CheckReport{Verdict: model.Pending, Pending: []string{"check"}}
	cases := map[string]string{
		"queued-batch.md": status.Queued(engine.View{Position: 1, Total: 3,
			Summary: "Testing in batch 4 (waiting on: check)", Batch: batch}, "o/r", "https://ci/run/1", "ready-to-merge"),
		"queued-waiting.md": status.Queued(engine.View{Position: 3, Total: 3,
			Summary: "Queued, position 3 of 3; this PR's own checks are waiting on: check", Waiting: &waiting},
			"o/r", "", "ready-to-merge"),
		"queued-ready.md": status.Queued(engine.View{Position: 2, Total: 3, Summary: "Queued, position 2 of 3"},
			"o/r", "", "ready-to-merge"),
		"removed.md": status.Removed(engine.Dequeued{PR: 9, Reason: model.FailedAlone,
			Detail: "failed: [check](https://ci/1)"}),
		"removed-plain.md": status.Removed(engine.Dequeued{PR: 9, Reason: model.Unlabelled}),
		"landed.md":        status.Landed(engine.Landed{Batch: batch}, 9, "o/r"),
	}
	for name, got := range cases {
		t.Run(name, func(t *testing.T) {
			want, err := os.ReadFile("testdata/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestACommitStatusDescriptionKeeps140Characters(t *testing.T) {
	if got := status.Short(strings.Repeat("é", 200)); len([]rune(got)) != 140 || !strings.HasSuffix(got, "...") {
		t.Fatalf("Short = %q", got)
	}
	if got := status.Short("short"); got != "short" {
		t.Fatalf("Short = %q", got)
	}
}
