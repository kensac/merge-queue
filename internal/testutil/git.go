// Package testutil builds real git repositories for tests.
package testutil

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// isolated marks a process whose git is isolated. It is a variable of this
// package's own: one of git's would also be set by a developer or a CI
// environment that isolates nothing else.
const isolated = "MERGE_QUEUE_TEST_ISOLATED"

// baseBranch is the base branch of every remote.
const baseBranch = "main"

// isolation is the environment that keeps git from the global and system
// configuration and from prompting, with dir holding the global
// configuration git reads in their place (none).
func isolation(dir string) map[string]string {
	return map[string]string{
		"GIT_CONFIG_GLOBAL":   filepath.Join(dir, "gitconfig"),
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_TERMINAL_PROMPT": "0",
		isolated:              "1",
	}
}

// identity is who the tests' commits are by.
var identity = []string{
	"GIT_AUTHOR_NAME=Author", "GIT_AUTHOR_EMAIL=author@example.com",
	"GIT_COMMITTER_NAME=Author", "GIT_COMMITTER_EMAIL=author@example.com",
}

// Isolate keeps git from reading the developer's global or system
// configuration, so hooks or commit signing cannot change what a test does.
// A package whose tests run in parallel isolates the process once, in
// TestMain, with IsolateProcess; Isolate then leaves it as it is.
func Isolate(t testing.TB) {
	t.Helper()
	if os.Getenv(isolated) != "" {
		return
	}
	for name, value := range isolation(t.TempDir()) {
		t.Setenv(name, value)
	}
}

// IsolateProcess isolates git for the whole test process; call it from
// TestMain. It returns a function that removes what it made.
func IsolateProcess() (func(), error) {
	dir, err := os.MkdirTemp("", "merge-queue-git-")
	if err != nil {
		return nil, err
	}
	for name, value := range isolation(dir) {
		if err := os.Setenv(name, value); err != nil {
			return nil, err
		}
	}
	return func() {
		_ = os.RemoveAll(dir)
		if templateRemote.dir != "" {
			_ = os.RemoveAll(templateRemote.dir)
		}
	}, nil
}

// Git runs git in dir and returns its trimmed output, failing the test on
// an error.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	output, err := runGit(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// runGit runs git in dir as the tests' identity and returns its trimmed
// output, or an error holding everything it printed.
func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), identity...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output)), nil
}

// Remote is a bare repository standing in for GitHub's, with a work tree to
// make commits in and a clone the queue runs from.
type Remote struct {
	t      testing.TB
	Bare   string
	Work   string
	Clone  string
	Base   string
	Branch string
}

// NewRemote is a bare remote whose base branch has one commit holding
// shared.txt, and a clone of it. Every remote starts as a copy of one made
// once per test process: copying files is much cheaper than the git
// processes that make them, on Windows most of all.
func NewRemote(t testing.TB) *Remote {
	t.Helper()
	Isolate(t)
	template, err := remoteTemplate()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(template.dir)); err != nil {
		t.Fatal(err)
	}
	r := &Remote{t: t, Bare: filepath.Join(dir, "origin.git"), Work: filepath.Join(dir, "work"),
		Clone: filepath.Join(dir, "clone"), Branch: baseBranch, Base: template.base}
	// The clone's origin is the template's remote; point it at this copy.
	// git writes the path, so git rewrites it: on Windows how it is spelled
	// in the configuration (separators, escaping, short names) varies.
	Git(t, r.Clone, "config", "remote.origin.url", r.Bare)
	return r
}

type template struct {
	dir  string
	base string
}

var (
	templateOnce   sync.Once
	templateRemote template
	errTemplate    error
)

// remoteTemplate makes, once, the remote every NewRemote copies. It lives
// for the test process; the cleanup IsolateProcess returns removes it.
func remoteTemplate() (template, error) {
	templateOnce.Do(func() { templateRemote, errTemplate = buildTemplate() })
	return templateRemote, errTemplate
}

// buildTemplate makes the template: a bare remote whose base branch has one
// commit, the work tree that made it, and a clone. Its caller has isolated
// git already.
func buildTemplate() (template, error) {
	dir, err := os.MkdirTemp("", "merge-queue-remote-")
	if err != nil {
		return template{}, err
	}
	bare, work, clone := filepath.Join(dir, "origin.git"), filepath.Join(dir, "work"), filepath.Join(dir, "clone")
	if err := os.MkdirAll(work, 0o755); err != nil {
		return template{}, err
	}
	if err := os.WriteFile(filepath.Join(work, "shared.txt"), []byte("base\n"), 0o644); err != nil {
		return template{}, err
	}
	for _, step := range [][]string{
		{dir, "init", "--quiet", "--bare", "-b", baseBranch, bare},
		{dir, "init", "--quiet", "-b", baseBranch, work},
		{work, "add", "-A"},
		{work, "commit", "--quiet", "-m", "base"},
		{work, "push", "--quiet", bare, "HEAD:refs/heads/" + baseBranch},
		{dir, "clone", "--quiet", bare, clone},
	} {
		if _, err := runGit(step[0], step[1:]...); err != nil {
			return template{}, err
		}
	}
	base, err := runGit(work, "rev-parse", "HEAD")
	if err != nil {
		return template{}, err
	}
	return template{dir: dir, base: base}, nil
}

// Write writes a file in the work tree.
func (r *Remote) Write(path, content string) {
	r.t.Helper()
	target := filepath.Join(r.Work, path)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// Commit commits everything in the work tree and returns the commit.
func (r *Remote) Commit(message string) string {
	r.t.Helper()
	Git(r.t, r.Work, "add", "-A")
	Git(r.t, r.Work, "commit", "--quiet", "--allow-empty", "-m", message)
	return Git(r.t, r.Work, "rev-parse", "HEAD")
}

// PullRequest commits files on top of from and publishes the commit as pull
// request number's head (refs/pull/N/head), returning it.
func (r *Remote) PullRequest(number int, from string, files map[string]string) string {
	r.t.Helper()
	// from may be a commit the queue made, which only the remote has.
	Git(r.t, r.Work, "fetch", "--quiet", r.Bare, "+refs/heads/*:refs/remotes/bare/*", "+refs/pull/*:refs/remotes/pull/*")
	Git(r.t, r.Work, "checkout", "--quiet", "--detach", from)
	for path, content := range files {
		r.Write(path, content)
	}
	head := r.Commit("work on " + strconv.Itoa(number))
	Git(r.t, r.Work, "push", "--quiet", "--force", r.Bare, head+":refs/pull/"+strconv.Itoa(number)+"/head")
	return head
}

// Advance commits files on top of the remote's base branch outside the
// queue, and returns the new base.
func (r *Remote) Advance(files map[string]string) string {
	r.t.Helper()
	Git(r.t, r.Work, "fetch", "--quiet", r.Bare, r.Branch)
	Git(r.t, r.Work, "checkout", "--quiet", "--detach", "FETCH_HEAD")
	for path, content := range files {
		r.Write(path, content)
	}
	head := r.Commit("outside the queue")
	Git(r.t, r.Work, "push", "--quiet", r.Bare, head+":refs/heads/"+r.Branch)
	return head
}

// Ref is what a ref of the bare remote points at, or "".
func (r *Remote) Ref(ref string) string {
	r.t.Helper()
	if strings.HasPrefix(ref, "refs/") {
		return ReadRef(r.Bare, ref)
	}
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", ref)
	cmd.Dir = r.Bare
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

// ReadRef is what a full ref name of the repository at gitDir points at, or
// "", read from its files rather than by running git: the fakes look refs up
// on every request, and a process each made the tests slow. A loose ref
// shadows a packed one, as in git.
func ReadRef(gitDir, ref string) string {
	if data, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(ref))); err == nil {
		value := strings.TrimSpace(string(data))
		if target, symbolic := strings.CutPrefix(value, "ref: "); symbolic {
			return ReadRef(gitDir, target)
		}
		return value
	}
	packed, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(packed), "\n") {
		if sha, name, ok := strings.Cut(line, " "); ok && name == ref && !strings.HasPrefix(line, "#") {
			return sha
		}
	}
	return ""
}
