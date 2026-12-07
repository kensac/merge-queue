// Package gitops builds batch branches: one squashed commit per pull request,
// on a base.
//
// Each pull request becomes the commit a GitHub squash merge would have made:
// its title with the number as the subject, its body as the message, its head
// commit's author as the author. Landing the batch by fast-forward then puts
// exactly these commits on the base, one per pull request.
//
// The build happens in a throwaway worktree, so it never touches the checkout
// it runs from, and a pull request's files are only ever merged, never run.
package gitops

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/kensac/merge-queue/internal/engine"
	"github.com/kensac/merge-queue/internal/model"
)

// WorkflowsDir is where GitHub reads workflows from; the workflow token
// cannot push a change to it.
const WorkflowsDir = ".github/workflows/"

// Committer is the identity the queue commits as.
var Committer = struct{ Name, Email string }{
	"github-actions[bot]", "41898282+github-actions[bot]@users.noreply.github.com",
}

// identity is a squash merge's identity: it needs one even though it commits
// nothing, and a fresh runner has none configured.
func identity() []string {
	return []string{
		"GIT_AUTHOR_NAME=" + Committer.Name,
		"GIT_AUTHOR_EMAIL=" + Committer.Email,
		"GIT_COMMITTER_NAME=" + Committer.Name,
		"GIT_COMMITTER_EMAIL=" + Committer.Email,
	}
}

// Candidate is a pull request to put in a batch.
type Candidate struct {
	Number int
	Head   string
	Title  string
	Body   string
}

// Error is a git command that failed.
type Error struct {
	Args   []string
	Stderr string
}

func (e *Error) Error() string {
	return fmt.Sprintf("git %s failed: %s", strings.Join(e.Args, " "), e.Stderr)
}

// Git runs git in one repository.
type Git struct {
	Dir    string
	Remote string
	ctx    context.Context
}

// New is git in dir, pushing to and fetching from origin.
func New(ctx context.Context, dir string) *Git {
	return &Git{Dir: dir, Remote: "origin", ctx: ctx}
}

func (g *Git) command(dir string, env []string, args ...string) *exec.Cmd {
	if dir == "" {
		dir = g.Dir
	}
	ctx := g.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	return cmd
}

// Run runs git and returns its trimmed output, or an error with its stderr.
func (g *Git) Run(dir string, env []string, args ...string) (string, error) {
	cmd := g.command(dir, env, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", &Error{args, strings.TrimSpace(stderr.String() + stdout.String())}
	}
	return strings.TrimSpace(stdout.String()), nil
}

// OK reports whether git succeeds.
func (g *Git) OK(dir string, args ...string) bool {
	return g.command(dir, nil, args...).Run() == nil
}

// Fetch fetches refspecs from the remote.
func (g *Git) Fetch(refspecs ...string) error {
	if len(refspecs) == 0 {
		return nil
	}
	_, err := g.Run("", nil, append([]string{"fetch", "--no-tags", "--quiet", g.Remote}, refspecs...)...)
	return err
}

// Has reports whether the commit is in the local repository.
func (g *Git) Has(sha string) bool { return g.OK("", "cat-file", "-e", sha+"^{commit}") }

// Push force-pushes a commit to a branch of the remote.
func (g *Git) Push(sha, branch string) error {
	_, err := g.Run("", nil, "push", "--force", "--quiet", g.Remote, sha+":refs/heads/"+branch)
	return err
}

// PRRef is where a pull request's head is fetched to.
func PRRef(number int) string { return fmt.Sprintf("refs/merge-queue/pr/%d", number) }

// Message is a pull request's squashed commit message.
func Message(c Candidate) string {
	subject := fmt.Sprintf("%s (#%d)", strings.TrimSpace(c.Title), c.Number)
	body := strings.TrimSpace(strings.ReplaceAll(c.Body, "\r\n", "\n"))
	if body == "" {
		return subject + "\n"
	}
	return subject + "\n\n" + body + "\n"
}

// Build squashes each candidate onto base in order, skipping what cannot apply.
func Build(g *Git, base string, candidates []Candidate, canPushWorkflows bool) (engine.BuildResult, error) {
	refspecs := make([]string, 0, len(candidates)+1)
	for _, c := range candidates {
		refspecs = append(refspecs, fmt.Sprintf("+refs/pull/%d/head:%s", c.Number, PRRef(c.Number)))
	}
	if !g.Has(base) {
		refspecs = append(refspecs, base)
	}
	if err := g.Fetch(refspecs...); err != nil {
		return engine.BuildResult{}, err
	}
	workdir, err := os.MkdirTemp("", "merge-queue-")
	if err != nil {
		return engine.BuildResult{}, err
	}
	defer func() {
		_, _ = g.Run("", nil, "worktree", "remove", "--force", workdir)
		_ = os.RemoveAll(workdir)
	}()
	if _, err := g.Run("", nil, "worktree", "add", "--detach", "--quiet", workdir, base); err != nil {
		return engine.BuildResult{}, err
	}
	return squashAll(g, workdir, base, candidates, canPushWorkflows)
}

func squashAll(g *Git, workdir, base string, candidates []Candidate, canPushWorkflows bool) (engine.BuildResult, error) {
	result := engine.BuildResult{Commits: map[int]string{}, Skipped: map[int]engine.Skip{}}
	reset := func() error {
		_, err := g.Run(workdir, nil, "reset", "--hard", "--quiet", "HEAD")
		return err
	}
	for _, c := range candidates {
		fetched, err := g.Run("", nil, "rev-parse", PRRef(c.Number))
		if err != nil {
			return result, err
		}
		if fetched != c.Head {
			result.Skipped[c.Number] = engine.Skip{
				Reason: model.NewPush,
				Detail: fmt.Sprintf("queued at %s, now at %s", engine.Short(c.Head), engine.Short(fetched)),
			}
			continue
		}
		if output, err := g.Run(workdir, identity(), "merge", "--squash", "--quiet", c.Head); err != nil {
			slog.Info("pull request does not apply", "pr", c.Number, "git", output+err.Error())
			conflicted, _ := g.Run(workdir, nil, "diff", "--name-only", "--diff-filter=U")
			if err := reset(); err != nil {
				return result, err
			}
			files := strings.Join(strings.Fields(conflicted), ", ")
			if files == "" {
				files = "unknown files"
			}
			// Tell the author whether rebasing now would help: a pull request
			// that applies to the base alone only conflicts with pull requests
			// ahead of it, and needs a rebase once those land.
			where := "the base branch"
			if g.OK("", "merge-tree", "--write-tree", base, c.Head) {
				where = "pull requests ahead of it in this batch"
			}
			result.Skipped[c.Number] = engine.Skip{
				Reason: model.Conflict, Detail: fmt.Sprintf("conflicts with %s in %s", where, files),
			}
			continue
		}
		changed, err := g.Run(workdir, nil, "diff", "--cached", "--name-only")
		if err != nil {
			return result, err
		}
		if strings.TrimSpace(changed) == "" {
			if err := reset(); err != nil {
				return result, err
			}
			result.Skipped[c.Number] = engine.Skip{Reason: model.NoChanges}
			continue
		}
		var touched []string
		for _, path := range strings.Fields(changed) {
			if strings.HasPrefix(path, WorkflowsDir) {
				touched = append(touched, path)
			}
		}
		if len(touched) > 0 && !canPushWorkflows {
			if err := reset(); err != nil {
				return result, err
			}
			result.Skipped[c.Number] = engine.Skip{Reason: model.WorkflowChange, Detail: strings.Join(touched, ", ")}
			continue
		}
		author, err := g.Run("", nil, "log", "-1", "--format=%an%x00%ae", c.Head)
		if err != nil {
			return result, err
		}
		name, email, _ := strings.Cut(author, "\x00")
		env := append(identity(), "GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email)
		// Whitespace only: a body line starting with # is kept, as a GitHub
		// squash merge keeps it.
		if _, err := g.Run(workdir, env, "commit", "--quiet", "--no-verify", "--cleanup=whitespace",
			"--message="+Message(c)); err != nil {
			return result, err
		}
		commit, err := g.Run(workdir, nil, "rev-parse", "HEAD")
		if err != nil {
			return result, err
		}
		result.Commits[c.Number] = commit
		result.Order = append(result.Order, c.Number)
		slog.Info("squashed pull request", "pr", c.Number, "commit", engine.Short(commit))
	}
	result.Head = base
	if len(result.Order) > 0 {
		head, err := g.Run(workdir, nil, "rev-parse", "HEAD")
		if err != nil {
			return result, err
		}
		result.Head = head
	}
	return result, nil
}
