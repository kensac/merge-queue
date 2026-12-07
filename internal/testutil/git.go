// Package testutil builds real git repositories for tests.
package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Isolate keeps git from reading the developer's global or system
// configuration, so hooks or commit signing cannot change what a test does.
// A package whose tests run in parallel isolates the process once, in
// TestMain, with IsolateProcess; Isolate then leaves it as it is.
func Isolate(t testing.TB) {
	t.Helper()
	if os.Getenv("GIT_CONFIG_NOSYSTEM") == "1" {
		return
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

// IsolateProcess isolates git for the whole test process; call it from
// TestMain. It returns a function that removes what it made.
func IsolateProcess() (func(), error) {
	dir, err := os.MkdirTemp("", "merge-queue-git-")
	if err != nil {
		return nil, err
	}
	for name, value := range map[string]string{
		"GIT_CONFIG_GLOBAL": filepath.Join(dir, "gitconfig"), "GIT_CONFIG_NOSYSTEM": "1", "GIT_TERMINAL_PROMPT": "0",
	} {
		if err := os.Setenv(name, value); err != nil {
			return nil, err
		}
	}
	return func() { _ = os.RemoveAll(dir) }, nil
}

// Git runs git in dir and returns its trimmed output, failing the test on
// an error.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Author", "GIT_AUTHOR_EMAIL=author@example.com",
		"GIT_COMMITTER_NAME=Author", "GIT_COMMITTER_EMAIL=author@example.com")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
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
// shared.txt, and a clone of it.
func NewRemote(t testing.TB) *Remote {
	t.Helper()
	Isolate(t)
	dir := t.TempDir()
	r := &Remote{t: t, Bare: filepath.Join(dir, "origin.git"), Work: filepath.Join(dir, "work"),
		Clone: filepath.Join(dir, "clone"), Branch: "main"}
	Git(t, dir, "init", "--quiet", "--bare", "-b", "main", r.Bare)
	Git(t, dir, "init", "--quiet", "-b", "main", r.Work)
	r.Write("shared.txt", "base\n")
	r.Base = r.Commit("base")
	Git(t, r.Work, "push", "--quiet", r.Bare, r.Base+":refs/heads/main")
	Git(t, dir, "clone", "--quiet", r.Bare, r.Clone)
	return r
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
	head := r.Commit("work on " + itoa(number))
	Git(r.t, r.Work, "push", "--quiet", "--force", r.Bare, head+":refs/pull/"+itoa(number)+"/head")
	return head
}

// Advance commits files on top of the remote's base branch outside the
// queue, and returns the new base.
func (r *Remote) Advance(files map[string]string) string {
	r.t.Helper()
	Git(r.t, r.Work, "fetch", "--quiet", r.Bare, "main")
	Git(r.t, r.Work, "checkout", "--quiet", "--detach", "FETCH_HEAD")
	for path, content := range files {
		r.Write(path, content)
	}
	head := r.Commit("outside the queue")
	Git(r.t, r.Work, "push", "--quiet", r.Bare, head+":refs/heads/main")
	return head
}

// Ref is what a ref of the bare remote points at, or "".
func (r *Remote) Ref(ref string) string {
	r.t.Helper()
	cmd := exec.Command("git", "rev-parse", "--verify", "--quiet", ref)
	cmd.Dir = r.Bare
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func itoa(n int) string { return strconv.Itoa(n) }
