package setupcheck_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The release build is written in three places, read here as text: the one
// that publishes the binaries, the one that writes and checks their
// checksums, and the one that picks a binary for a runner.
var (
	goreleaserList    = regexp.MustCompile(`(?m)^\s+(goos|goarch): \[([^\]]*)\]$`)
	goreleaserLdflags = regexp.MustCompile(`(?m)^\s+ldflags:\n\s+- (.*)$`)
	scriptTargets     = regexp.MustCompile(`(?m)^targets=\(([^)]*)\)$`)
	scriptLdflags     = regexp.MustCompile(`-ldflags "([^"]*)"`)
)

func readFromRoot(t *testing.T, name ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{root()}, name...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// goreleaserTargets is every goos/goarch pair .goreleaser.yaml builds.
func goreleaserTargets(t *testing.T, text string) []string {
	t.Helper()
	lists := map[string][]string{}
	for _, match := range goreleaserList.FindAllStringSubmatch(text, -1) {
		for _, value := range strings.Split(match[2], ",") {
			lists[match[1]] = append(lists[match[1]], strings.TrimSpace(value))
		}
	}
	if len(lists["goos"]) == 0 || len(lists["goarch"]) == 0 {
		t.Fatal(".goreleaser.yaml has no goos or goarch list on one line")
	}
	var targets []string
	for _, goos := range lists["goos"] {
		for _, goarch := range lists["goarch"] {
			targets = append(targets, goos+"/"+goarch)
		}
	}
	slices.Sort(targets)
	return targets
}

// The checksums committed before a tag are of what scripts/release-files.sh
// builds, and the release refuses binaries that differ from them. A flag or
// target changed in only one of the two is found then, with the tag already
// pushed; this finds it on the pull request.
func TestTheReleaseIsBuiltTheSameWayWhereverItIsWritten(t *testing.T) {
	t.Parallel()
	goreleaser := readFromRoot(t, ".goreleaser.yaml")
	script := readFromRoot(t, "scripts", "release-files.sh")
	install := readFromRoot(t, "scripts", "install.sh")

	match := scriptTargets.FindStringSubmatch(script)
	if match == nil {
		t.Fatal("scripts/release-files.sh has no targets=(...) line")
	}
	targets := strings.Fields(match[1])
	slices.Sort(targets)
	if want := goreleaserTargets(t, goreleaser); !slices.Equal(targets, want) {
		t.Errorf("scripts/release-files.sh builds %v, .goreleaser.yaml builds %v", targets, want)
	}

	for _, flag := range []string{"CGO_ENABLED=0", "-trimpath", "-buildvcs=false"} {
		for name, text := range map[string]string{".goreleaser.yaml": goreleaser, "scripts/release-files.sh": script} {
			if !strings.Contains(text, flag) {
				t.Errorf("%s does not build with %s", name, flag)
			}
		}
	}

	released := goreleaserLdflags.FindStringSubmatch(goreleaser)
	checked := scriptLdflags.FindStringSubmatch(script)
	if released == nil || checked == nil {
		t.Fatalf("found no ldflags: .goreleaser.yaml %q, scripts/release-files.sh %q", released, checked)
	}
	// The version is the tag in one and the script's argument in the other.
	if got, want := strings.ReplaceAll(checked[1], "$version", "{{ .Tag }}"), strings.TrimSpace(released[1]); got != want {
		t.Errorf("scripts/release-files.sh links with %q, .goreleaser.yaml with %q", got, want)
	}

	// A target the install step cannot name is a binary no runner downloads.
	for _, target := range targets {
		goos, goarch, _ := strings.Cut(target, "/")
		for _, assignment := range []string{"os=" + goos + " ;;", "arch=" + goarch + " ;;"} {
			if !strings.Contains(install, assignment) {
				t.Errorf("scripts/install.sh maps no runner to %s (no %q)", target, assignment)
			}
		}
	}
}
