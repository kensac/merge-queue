package domain_test

import (
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// deepestPath is a path as deep as one can be: GitHub refuses a path longer
// than 4096 bytes, which a/a/a/... fills with 2048 segments.
var deepestPath = strings.TrimSuffix(strings.Repeat("a/", 2048), "/")

// A pull request's paths are its author's to choose, and every reconcile
// matches each against every glob: a miss must cost the pattern's length
// times the path's, however many ** the pattern holds.
func BenchmarkMatchPathGlobMissesADeepPath(b *testing.B) {
	for _, pattern := range []string{"**/x", "**/a/**/x", "**/a/**/a/**/x"} {
		b.Run(pattern, func(b *testing.B) {
			for b.Loop() {
				if domain.MatchPathGlob(pattern, deepestPath) {
					b.Fatal("matched")
				}
			}
		})
	}
}
