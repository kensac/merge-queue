// Package gitrepo is the Git port of internal/executor: it builds batches,
// one entry commit per entry on a batch base, and pushes them.
//
// Each entry becomes the commit a GitHub squash merge would have made: its
// pull request's title with the number as the subject, its body as the
// message, its head commit's author as the author. Landing the batch by
// fast-forward then puts exactly these commits on the base branch.
//
// The build happens in a throwaway worktree, so it never touches the checkout
// it runs from, and a pull request's files are only ever merged, never run.
package gitrepo

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kensac/merge-queue/v2/internal/domain"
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

// noHooks are the options that keep git from running any hook (invariant 7).
// Where git looks for hooks is configuration, and a checkout may say a path
// in the tree (core.hooksPath = .husky): the throwaway worktree holds a pull
// request's files once it is applied, so its post-merge, prepare-commit-msg,
// post-commit and reference-transaction hooks would run with the queue's
// token in their environment. The null device holds none.
func noHooks() []string { return []string{"-c", "core.hooksPath=" + os.DevNull} }

// CommandError is a git command that failed.
type CommandError struct {
	Args   []string
	Stderr string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("git %s failed: %s", strings.Join(e.Args, " "), e.Stderr)
}

// Repository is a local clone that batches are built in and pushed from.
type Repository struct {
	Dir    string
	Remote string
	// CanPushWorkflows: the token pushing batches may change
	// .github/workflows. The workflow token on Actions may not.
	CanPushWorkflows bool
}

// New is the clone in dir, pushing to and fetching from origin.
func New(dir string, canPushWorkflows bool) *Repository {
	return &Repository{Dir: dir, Remote: "origin", CanPushWorkflows: canPushWorkflows}
}

func (g *Repository) command(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	if dir == "" {
		dir = g.Dir
	}
	cmd := exec.CommandContext(ctx, "git", append(noHooks(), args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	return cmd
}

// Run runs git in dir ("" for the clone) and returns its trimmed output, or
// a CommandError with its stderr.
func (g *Repository) Run(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	output, err := g.output(ctx, dir, env, args...)
	return strings.TrimSpace(output), err
}

// output is Run's output untrimmed, for output whose spaces matter.
func (g *Repository) output(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := g.command(ctx, dir, env, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", &CommandError{args, strings.TrimSpace(stderr.String() + stdout.String())}
	}
	return stdout.String(), nil
}

// Succeeds reports whether git succeeds.
func (g *Repository) Succeeds(ctx context.Context, dir string, args ...string) bool {
	return g.command(ctx, dir, nil, args...).Run() == nil
}

// Fetch fetches refspecs from the remote.
func (g *Repository) Fetch(ctx context.Context, refspecs ...string) error {
	if len(refspecs) == 0 {
		return nil
	}
	_, err := g.Run(ctx, "", nil, append([]string{"fetch", "--no-tags", "--quiet", g.Remote}, refspecs...)...)
	return err
}

// HasCommit reports whether the commit is in the clone.
func (g *Repository) HasCommit(ctx context.Context, commit domain.CommitSHA) bool {
	return g.Succeeds(ctx, "", "cat-file", "-e", string(commit)+"^{commit}")
}

// Push implements the port: it force-pushes a commit to a branch of the
// remote.
func (g *Repository) Push(ctx context.Context, commit domain.CommitSHA, branch domain.BranchName) error {
	_, err := g.Run(ctx, "", nil, "push", "--force", "--quiet", g.Remote, string(commit)+":refs/heads/"+string(branch))
	return err
}

// PullRequestRef is where a pull request's head is fetched to.
func PullRequestRef(number domain.PullRequestNumber) string {
	return fmt.Sprintf("refs/merge-queue/pr/%d", number)
}

// EntryCommitMessage is a candidate's entry commit message.
func EntryCommitMessage(candidate domain.BatchCandidate) string {
	subject := fmt.Sprintf("%s (#%d)", strings.TrimSpace(candidate.Title), candidate.Entry)
	body := strings.TrimSpace(strings.ReplaceAll(candidate.Body, "\r\n", "\n"))
	if body == "" {
		return subject + "\n"
	}
	return subject + "\n\n" + body + "\n"
}

// MergeCommitMessage is a candidate's merge commit message under the merge
// landing style, as GitHub writes it.
func MergeCommitMessage(candidate domain.BatchCandidate) string {
	return fmt.Sprintf("Merge pull request #%d from %s\n\n%s\n", candidate.Entry, candidate.HeadBranch,
		strings.TrimSpace(candidate.Title))
}

// BuildBatch implements the port: it applies each candidate onto the batch
// base in order, squashed or merged in build.Style, leaving out what
// cannot apply. It does not push.
func (g *Repository) BuildBatch(ctx context.Context, build domain.BuildBatch) (domain.BuildOutcome, error) {
	refspecs := make([]string, 0, len(build.Candidates)+1)
	for _, candidate := range build.Candidates {
		refspecs = append(refspecs, fmt.Sprintf("+refs/pull/%d/head:%s", candidate.Entry, PullRequestRef(candidate.Entry)))
		if candidate.StackedOn != "" && !g.HasCommit(ctx, candidate.StackedOn) {
			refspecs = append(refspecs, string(candidate.StackedOn))
		}
	}
	if !g.HasCommit(ctx, build.BatchBase) {
		refspecs = append(refspecs, string(build.BatchBase))
	}
	if err := g.Fetch(ctx, refspecs...); err != nil {
		return domain.BuildOutcome{}, fmt.Errorf("fetching batch %d's pull requests: %w", build.Batch, err)
	}
	worktree, err := os.MkdirTemp("", "merge-queue-")
	if err != nil {
		return domain.BuildOutcome{}, fmt.Errorf("building batch %d: %w", build.Batch, err)
	}
	defer func() {
		_, _ = g.Run(context.WithoutCancel(ctx), "", nil, "worktree", "remove", "--force", worktree)
		_ = os.RemoveAll(worktree)
	}()
	if _, err := g.Run(ctx, "", nil, "worktree", "add", "--detach", "--quiet", worktree, string(build.BatchBase)); err != nil {
		return domain.BuildOutcome{}, err
	}
	outcome, err := g.applyCandidates(ctx, worktree, build)
	if err != nil {
		return outcome, fmt.Errorf("building batch %d: %w", build.Batch, err)
	}
	return outcome, nil
}

func (g *Repository) applyCandidates(ctx context.Context, worktree string, build domain.BuildBatch) (domain.BuildOutcome, error) {
	outcome := domain.BuildOutcome{
		EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{},
		LeftOut:      map[domain.PullRequestNumber]domain.LeftOut{},
	}
	reset := func() error {
		_, err := g.Run(ctx, worktree, nil, "reset", "--hard", "--quiet", "HEAD")
		return err
	}
	for _, candidate := range build.Candidates {
		fetched, err := g.Run(ctx, "", nil, "rev-parse", PullRequestRef(candidate.Entry))
		if err != nil {
			return outcome, err
		}
		if domain.CommitSHA(fetched) != candidate.Head {
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{
				Reason: domain.WithdrawnNewPush,
				Detail: fmt.Sprintf("queued at %s, now at %s", candidate.Head.Short(), domain.CommitSHA(fetched).Short()),
			}
			continue
		}
		head := string(candidate.Head)
		if build.Style == domain.MergeLanding && g.Succeeds(ctx, worktree, "merge-base", "--is-ancestor", head, "HEAD") {
			// Everything it has is already in the batch: nothing to merge.
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{Reason: domain.EvictedNoChanges}
			continue
		}
		apply := []string{"merge", "--squash", "--quiet", head}
		if build.Style == domain.SquashLanding && candidate.StackedOn != "" {
			// Its change is what it adds to the entry it is stacked on, which
			// may have landed as a squash its history does not contain: pick
			// that change alone.
			change, err := g.stackedChange(ctx, candidate)
			if err != nil {
				return outcome, err
			}
			apply = []string{"cherry-pick", "--no-commit", change}
		}
		if build.Style == domain.MergeLanding {
			// Stop before committing, so the change can be checked as a
			// squash's is; hooks never run (--no-verify on the commit).
			apply = []string{"merge", "--no-ff", "--no-commit", "--quiet", head}
		}
		if output, err := g.Run(ctx, worktree, identity(), apply...); err != nil {
			slog.Info("entry does not apply", "batch", build.Batch, "entry", int(candidate.Entry), "git", output+err.Error())
			conflicted, _ := g.changedPaths(ctx, worktree, "--diff-filter=U")
			if err := reset(); err != nil {
				return outcome, err
			}
			files := joinPaths(conflicted)
			if files == "" {
				files = "unknown files"
			}
			// Tell the author whether rebasing now would help: a pull request
			// that applies to the batch base alone only conflicts with entries
			// ahead of it, and needs a rebase once those land.
			where := "the base branch"
			if g.Succeeds(ctx, "", "merge-tree", "--write-tree", string(build.BatchBase), head) {
				where = "pull requests ahead of it in this batch"
			}
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{
				Reason: domain.EvictedConflict, Detail: fmt.Sprintf("conflicts with %s in %s", where, files),
			}
			continue
		}
		changed, err := g.changedPaths(ctx, worktree, "--cached")
		if err != nil {
			return outcome, err
		}
		if len(changed) == 0 {
			if err := reset(); err != nil {
				return outcome, err
			}
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{Reason: domain.EvictedNoChanges}
			continue
		}
		var workflows []string
		for _, path := range changed {
			if strings.HasPrefix(path, WorkflowsDir) {
				workflows = append(workflows, path)
			}
		}
		if len(workflows) > 0 && !g.CanPushWorkflows {
			if err := reset(); err != nil {
				return outcome, err
			}
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{
				Reason: domain.EvictedWorkflowChange, Detail: joinPaths(workflows),
			}
			continue
		}
		if err := g.commitEntry(ctx, worktree, build.Style, candidate); err != nil {
			return outcome, err
		}
		commit, err := g.Run(ctx, worktree, nil, "rev-parse", "HEAD")
		if err != nil {
			return outcome, err
		}
		outcome.EntryCommits[candidate.Entry] = domain.CommitSHA(commit)
		outcome.Applied = append(outcome.Applied, candidate.Entry)
		slog.Info("applied entry", "style", string(build.Style), "batch", build.Batch, "entry", int(candidate.Entry), "commit", domain.CommitSHA(commit).Short())
	}
	outcome.Candidate = build.BatchBase
	if len(outcome.Applied) > 0 {
		head, err := g.Run(ctx, worktree, nil, "rev-parse", "HEAD")
		if err != nil {
			return outcome, err
		}
		outcome.Candidate = domain.CommitSHA(head)
	}
	return outcome, nil
}

// changedPaths is the paths git diff names in the worktree with args, each
// exactly as it is in the tree: separated by NULs, git neither quotes a path
// nor leaves one to be split on its spaces.
func (g *Repository) changedPaths(ctx context.Context, worktree string, args ...string) ([]string, error) {
	output, err := g.output(ctx, worktree, nil, append([]string{"diff", "--name-only", "-z"}, args...)...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for path := range strings.SplitSeq(output, "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// joinPaths names paths in a departure's detail, which goes in the status
// comment, the run log and notifications. A path is its author's to choose
// and may hold anything but a NUL: one with a control character (a line break
// would start a line of the log, where the runner reads workflow commands)
// is quoted as Go quotes a string, and every other is as it is in the tree.
func joinPaths(paths []string) string {
	named := make([]string, len(paths))
	for i, path := range paths {
		named[i] = path
		if strings.ContainsFunc(path, unicode.IsControl) || !utf8.ValidString(path) {
			named[i] = strconv.Quote(path)
		}
	}
	return strings.Join(named, ", ")
}

// stackedChange is a commit holding what a stacked candidate adds to the
// entry it is stacked on: its tree, on the commit the two last shared.
func (g *Repository) stackedChange(ctx context.Context, candidate domain.BatchCandidate) (string, error) {
	shared, err := g.Run(ctx, "", nil, "merge-base", string(candidate.Head), string(candidate.StackedOn))
	if err != nil {
		return "", fmt.Errorf("finding where %s left the entry it is stacked on: %w", candidate.Entry, err)
	}
	change, err := g.Run(ctx, "", identity(), "commit-tree", string(candidate.Head)+"^{tree}", "-p", shared,
		"-m", "stacked change of "+candidate.Entry.String())
	if err != nil {
		return "", fmt.Errorf("isolating %s's stacked change: %w", candidate.Entry, err)
	}
	return change, nil
}

// commitEntry commits the applied candidate: as its author when squashed, as
// the queue when merged (the merged commits keep their authors).
func (g *Repository) commitEntry(ctx context.Context, worktree string, style domain.LandingStyle, candidate domain.BatchCandidate) error {
	env := identity()
	message := MergeCommitMessage(candidate)
	if style != domain.MergeLanding {
		author, err := g.Run(ctx, "", nil, "log", "-1", "--format=%an%x00%ae", string(candidate.Head))
		if err != nil {
			return err
		}
		// A head commit made by hand can name no author, which git refuses
		// to commit as: the entry commit is then the queue's own, rather
		// than a build that fails for every entry, every reconcile.
		if name, email, _ := strings.Cut(author, "\x00"); namesSomeone(name) {
			env = append(env, "GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email)
		}
		message = EntryCommitMessage(candidate)
	}
	// Whitespace only: a body line starting with # is kept, as GitHub keeps it.
	_, err := g.Run(ctx, worktree, env, "commit", "--quiet", "--no-verify", "--cleanup=whitespace", "--message="+message)
	return err
}

// namesSomeone reports whether git commits as an author of this name: it
// refuses one with nothing but control characters, spaces and the punctuation
// it strips from the ends of a name (crud, in git's ident.c).
func namesSomeone(name string) bool {
	return strings.ContainsFunc(name, func(r rune) bool {
		return r > ' ' && !strings.ContainsRune(`.,:;<>"\'`, r)
	})
}
