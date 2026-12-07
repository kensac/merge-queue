package domain_test

import (
	"testing"

	"github.com/kensac/merge-queue/internal/domain"
)

func TestPathGlobsMatchWithinASegmentAndAcrossThemWithDoubleStar(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pattern, name string
		match         bool
	}{
		{"db/migrations/**", "db/migrations/001.sql", true},
		{"db/migrations/**", "db/migrations/2026/01/001.sql", true},
		{"db/migrations/**", "db/migrations", true},
		{"db/migrations/**", "db/seed.sql", false},
		{"**/*.sql", "schema.sql", true},
		{"**/*.sql", "a/b/schema.sql", true},
		{"**/*.sql", "a/b/schema.go", false},
		{"*.lock", "go.lock", true},
		{"*.lock", "web/yarn.lock", false},
		{"web/**/package.json", "web/package.json", true},
		{"web/**/package.json", "web/apps/site/package.json", true},
		{"[", "[", false},
	}
	for _, c := range cases {
		if got := domain.MatchPathGlob(c.pattern, c.name); got != c.match {
			t.Errorf("MatchPathGlob(%q, %q) = %v, want %v", c.pattern, c.name, got, c.match)
		}
	}
}
