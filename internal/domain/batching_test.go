package domain_test

import (
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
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

func TestAPullRequestIsNotJudgedOnTheSecondStage(t *testing.T) {
	t.Parallel()
	settings := domain.Settings{SecondStageChecks: []domain.CheckName{"e2e"}}
	both := []domain.CheckRequirement{{Name: "ci"}, {Name: "e2e"}}
	if own := settings.OwnRequirements(both); len(own) != 1 || own[0].Name != "ci" {
		t.Fatalf("own = %v", own)
	}
	if own := settings.OwnRequirements(both[1:]); len(own) != 1 || own[0].Name != "e2e" {
		t.Fatalf("with only the second stage required, own = %v", own)
	}
}
