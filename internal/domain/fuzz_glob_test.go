package domain_test

import (
	"path"
	"strings"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// referenceGlob is what MatchPathGlob means, written as its definition:
// a ** segment matches any number of segments, tried one by one, and every
// other segment is path.Match's. It takes time exponential in the number of
// ** segments, which is why it is not what the queue runs.
func referenceGlob(pattern, name []string) bool {
	if len(pattern) == 0 {
		return len(name) == 0
	}
	if pattern[0] == "**" {
		for skip := 0; skip <= len(name); skip++ {
			if referenceGlob(pattern[1:], name[skip:]) {
				return true
			}
		}
		return false
	}
	if len(name) == 0 {
		return false
	}
	if ok, err := path.Match(pattern[0], name[0]); err != nil || !ok {
		return false
	}
	return referenceGlob(pattern[1:], name[1:])
}

// referenceSegments bounds the segments the reference is asked about: its
// worst case, eleven ** before a segment that never matches, then takes
// milliseconds rather than minutes.
const referenceSegments = 12

// A glob comes from the configuration and a path from a pull request, whose
// author chooses it. Any pair matches exactly as the definition says, and a
// pattern without ** is path.Match segment by segment.
func FuzzMatchPathGlob(f *testing.F) {
	for _, seed := range [][2]string{
		{"web/**", "web/src/app.ts"}, {"**", ""}, {"**/*.go", "main.go"}, {"**/a/**/b", "a/a/b/a/b"},
		{"a/**/**/b", "a/b"}, {"docs/*.md", "docs/guide/a.md"}, {"[", "["}, {"a/[b-", "a/b"}, {"**/[", "x/["},
		{"a//b", "a//b"}, {"**/", "a/"}, {"/**", "/a"}, {"a**", "ab/c"}, {`\**`, "*x"}, {"?", "é"},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, pattern, name string) {
		patternSegments, nameSegments := strings.Split(pattern, "/"), strings.Split(name, "/")
		if len(patternSegments) > referenceSegments || len(nameSegments) > referenceSegments {
			t.Skip("too long for the reference")
		}
		got := domain.MatchPathGlob(pattern, name)
		if want := referenceGlob(patternSegments, nameSegments); got != want {
			t.Fatalf("MatchPathGlob(%q, %q) = %v, want %v", pattern, name, got, want)
		}
		if !strings.Contains(pattern, "**") && !strings.Contains(pattern, "/") && !strings.Contains(name, "/") {
			if want, err := path.Match(pattern, name); err == nil && got != want {
				t.Fatalf("MatchPathGlob(%q, %q) = %v, but path.Match says %v", pattern, name, got, want)
			}
		}
		if domain.MatchPathGlob("above/"+pattern, "above/"+name) != got || domain.MatchPathGlob(pattern+"/below", name+"/below") != got {
			t.Fatalf("MatchPathGlob(%q, %q) = %v, but not so under a directory or over a file", pattern, name, got)
		}
		if !domain.MatchPathGlob("**", name) || (got && !domain.MatchPathGlob("**/"+pattern+"/**", "above/"+name+"/below")) {
			t.Fatalf("MatchPathGlob(%q, %q) = %v, but ** does not match around it", pattern, name, got)
		}
	})
}
