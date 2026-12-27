package domain

import "fmt"

// LandingStyle is how each entry's change is put on the base, and so what
// its entry commit is ([queue] landing).
type LandingStyle string

const (
	// SquashLanding squashes each entry into one entry commit whose message
	// is its title and body, and closes the pull request with a link to it.
	SquashLanding LandingStyle = "squash"
	// MergeLanding merges each entry's head with a merge commit, keeping its
	// commits. Once the base holds the head, GitHub shows the pull request
	// as merged.
	MergeLanding LandingStyle = "merge"
)

// LandingStyleNamed is the landing style called name.
func LandingStyleNamed(name string) (LandingStyle, error) {
	switch style := LandingStyle(name); style {
	case SquashLanding, MergeLanding:
		return style, nil
	}
	return "", fmt.Errorf("unknown landing style %q; known: %s, %s", name, MergeLanding, SquashLanding)
}
