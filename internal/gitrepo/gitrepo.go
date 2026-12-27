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
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kensac/merge-queue/v2/internal/domain"
)

// workflowsDir is where GitHub reads workflows from; the workflow token
// cannot push a change to it.
const workflowsDir = ".github/workflows/"

// committer is the identity the queue commits as.
var committer = struct{ Name, Email string }{
	"github-actions[bot]", "41898282+github-actions[bot]@users.noreply.github.com",
}

// maxPathsNamed is how many paths an eviction's detail names before it counts
// the rest. The detail is for a person to read in a status comment, and
// GitHub refuses a comment over 65,536 characters: a conflict across a whole
// repository would pass that and stop the reconcile that reports it.
const maxPathsNamed = 20

// namePaths lists paths for a person, counting those past maxPathsNamed.
func namePaths(paths []string) string {
	named := make([]string, min(len(paths), maxPathsNamed))
	for i := range named {
		named[i] = namePath(paths[i])
	}
	list := strings.Join(named, ", ")
	if more := len(paths) - len(named); more > 0 {
		return fmt.Sprintf("%s and %d more", list, more)
	}
	return list
}

// namePath names a path in a departure's detail, which goes in the status
// comment, the run log and notifications. A path is its author's to choose
// and may hold anything but a NUL: one with a control character (a line break
// would start a line of the log, where the runner reads workflow commands)
// is quoted as Go quotes a string, and every other is as it is in the tree.
func namePath(path string) string {
	if strings.ContainsFunc(path, unicode.IsControl) || !utf8.ValidString(path) {
		return strconv.Quote(path)
	}
	return path
}

// identity is a squash merge's identity: it needs one even though it commits
// nothing, and a fresh runner has none configured.
func identity() []string {
	return []string{
		"GIT_AUTHOR_NAME=" + committer.Name,
		"GIT_AUTHOR_EMAIL=" + committer.Email,
		"GIT_COMMITTER_NAME=" + committer.Name,
		"GIT_COMMITTER_EMAIL=" + committer.Email,
	}
}

// noHooks are the options that keep git from running any hook (invariant 7).
// Where git looks for hooks is configuration, and a checkout may say a path
// in the tree (core.hooksPath = .husky): the throwaway worktree holds a pull
// request's files once it is applied, so its post-merge, prepare-commit-msg,
// post-commit and reference-transaction hooks would run with the queue's
// token in their environment. The null device holds none.
func noHooks() []string { return []string{"-c", "core.hooksPath=" + os.DevNull} }

// noMaintenance are the options that keep git from tidying the clone after a
// fetch or a merge. It does so in the background, and prunes any worktree
// whose directory is not whole: one that "git worktree add" is still making
// at that moment is deleted under it, and the build fails. The clone lasts
// one run and gains nothing from being tidied.
func noMaintenance() []string { return []string{"-c", "maintenance.auto=false"} }

// CommandError is a git command that failed.
type CommandError struct {
	Args   []string
	Stderr string
	// Err is why it failed: its exit status, that git could not be started,
	// or the end of the reconcile's context, which killed it.
	Err error
}

func (e *CommandError) Error() string {
	command := "git " + strings.Join(e.Args, " ")
	switch {
	case e.Err != nil && e.Stderr == "":
		// Killed or never started, git said nothing: the cause is all there is.
		return fmt.Sprintf("%s failed: %v", command, e.Err)
	case errors.Is(e.Err, context.Canceled) || errors.Is(e.Err, context.DeadlineExceeded):
		return fmt.Sprintf("%s was stopped (%v): %s", command, e.Err, e.Stderr)
	}
	// An exit status adds nothing to what git said.
	return fmt.Sprintf("%s failed: %s", command, e.Stderr)
}

// Unwrap is why the command failed.
func (e *CommandError) Unwrap() error { return e.Err }

// DefaultWaitDelay is how long a run waits, once git has exited or the
// reconcile's context ended and killed it, for git's output to close: a helper git started
// (git-remote-https, ssh, a credential helper) can hold it open, and is not
// waited for. The same five seconds internal/lanecommand gives a command's
// descendants: long enough for a pipe to drain, short against a job's
// cancellation grace.
const DefaultWaitDelay = 5 * time.Second

// Repository is a local clone that batches are built in and pushed from.
type Repository struct {
	Dir    string
	Remote string
	// CanPushWorkflows: the token pushing batches may change
	// .github/workflows. The workflow token on Actions may not.
	CanPushWorkflows bool
	// WaitDelay is DefaultWaitDelay; tests shorten it.
	WaitDelay time.Duration
}

// New is the clone in dir, pushing to and fetching from origin.
func New(dir string, canPushWorkflows bool) *Repository {
	return &Repository{Dir: dir, Remote: "origin", CanPushWorkflows: canPushWorkflows, WaitDelay: DefaultWaitDelay}
}

// command is git with args in dir ("" for the clone), cut off from what the
// machine it runs on could add to a build:
//
//   - no hook runs. The clone's hooks directory, or a core.hooksPath a
//     runner sets, would otherwise run on the worktree's checkout, on each
//     merge and on each commit;
//   - git tidies nothing behind the build's back (noMaintenance);
//   - git never waits at a prompt for credentials nobody is there to type.
func (g *Repository) command(ctx context.Context, dir string, env []string, args ...string) *exec.Cmd {
	if dir == "" {
		dir = g.Dir
	}
	cmd := exec.CommandContext(ctx, "git", slices.Concat(noHooks(), noMaintenance(), args)...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), env...)
	// Without it a killed git whose helper still holds its output is waited
	// for until the helper exits, and the cancelled reconcile with it.
	cmd.WaitDelay = g.WaitDelay
	return cmd
}

// run runs git in dir ("" for the clone) and returns its trimmed output, or
// a CommandError with its stderr.
func (g *Repository) run(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	output, err := g.output(ctx, dir, env, args...)
	return strings.TrimSpace(output), err
}

// output is run's output untrimmed, for output whose spaces matter.
func (g *Repository) output(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return capture(ctx, g.command(ctx, dir, env, args...), args)
}

// capture runs a git command and returns its output, or a CommandError
// naming args with what git said.
func capture(ctx context.Context, cmd *exec.Cmd, args []string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil && !leftAHelper(cmd, err) {
		if cause := context.Cause(ctx); cause != nil {
			// Run reports the kill ("signal: killed"), not what asked for it.
			err = cause
		}
		return "", &CommandError{Args: args, Stderr: strings.TrimSpace(stderr.String() + stdout.String()), Err: err}
	}
	return stdout.String(), nil
}

// succeeds reports whether git succeeds.
func (g *Repository) succeeds(ctx context.Context, dir string, args ...string) bool {
	// Its output is not read, so a helper holding it is never waited for.
	return g.command(ctx, dir, nil, args...).Run() == nil
}

// leftAHelper reports whether the run's only error is that something still
// held git's output after the wait delay. A git that exited with success
// did what it was asked; what it left behind (a credential cache, a
// maintenance run) is no failure of the command.
func leftAHelper(cmd *exec.Cmd, err error) bool {
	return errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success()
}

// fetch fetches refspecs from the remote.
func (g *Repository) fetch(ctx context.Context, refspecs ...string) error {
	if len(refspecs) == 0 {
		return nil
	}
	_, err := g.run(ctx, "", nil, append([]string{"fetch", "--no-tags", "--quiet", g.Remote}, refspecs...)...)
	return err
}

// hasCommit reports whether the commit is in the clone.
func (g *Repository) hasCommit(ctx context.Context, commit domain.CommitSHA) bool {
	return g.succeeds(ctx, "", "cat-file", "-e", string(commit)+"^{commit}")
}

// Push implements the port: it force-pushes a commit to a branch of the
// remote.
func (g *Repository) Push(ctx context.Context, commit domain.CommitSHA, branch domain.BranchName) error {
	_, err := g.run(ctx, "", nil, "push", "--force", "--quiet", g.Remote, string(commit)+":refs/heads/"+string(branch))
	return err
}

// pullRequestRef is where a pull request's head is fetched to: a namespace of
// the queue's own, so the fetch moves no branch of the clone.
func pullRequestRef(number domain.PullRequestNumber) string {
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
		refspecs = append(refspecs, fmt.Sprintf("+refs/pull/%d/head:%s", candidate.Entry, pullRequestRef(candidate.Entry)))
		if candidate.StackedOn != "" && !g.hasCommit(ctx, candidate.StackedOn) {
			refspecs = append(refspecs, string(candidate.StackedOn))
		}
	}
	if !g.hasCommit(ctx, build.BatchBase) {
		refspecs = append(refspecs, string(build.BatchBase))
	}
	if err := g.fetch(ctx, refspecs...); err != nil {
		return domain.BuildOutcome{}, fmt.Errorf("fetching batch %d's pull requests: %w", build.Batch, err)
	}
	outcome, err := g.buildInWorktree(ctx, build)
	if err != nil {
		return outcome, fmt.Errorf("building batch %d: %w", build.Batch, err)
	}
	return outcome, nil
}

// buildInWorktree applies the candidates in a worktree of its own at the
// batch base, and removes it.
func (g *Repository) buildInWorktree(ctx context.Context, build domain.BuildBatch) (domain.BuildOutcome, error) {
	worktree, err := os.MkdirTemp("", "merge-queue-")
	if err != nil {
		return domain.BuildOutcome{}, fmt.Errorf("making a directory for its worktree: %w", err)
	}
	defer func() {
		_, _ = g.run(context.WithoutCancel(ctx), "", nil, "worktree", "remove", "--force", worktree)
		_ = os.RemoveAll(worktree)
	}()
	if _, err := g.run(ctx, "", nil, "worktree", "add", "--detach", "--quiet", worktree, string(build.BatchBase)); err != nil {
		return domain.BuildOutcome{}, err
	}
	return g.applyCandidates(ctx, worktree, build)
}

// applyCandidates applies each candidate in the worktree in order. The
// candidate commit is the last entry commit, or the batch base when nothing
// applied.
func (g *Repository) applyCandidates(ctx context.Context, worktree string, build domain.BuildBatch) (domain.BuildOutcome, error) {
	outcome := domain.BuildOutcome{
		Candidate:    build.BatchBase,
		EntryCommits: map[domain.PullRequestNumber]domain.CommitSHA{},
		LeftOut:      map[domain.PullRequestNumber]domain.LeftOut{},
	}
	fetched, err := g.fetchedHeads(ctx, build.Candidates)
	if err != nil {
		return outcome, err
	}
	for i, candidate := range build.Candidates {
		if below, leftOut := stackedOnLeftOut(build, candidate, outcome.LeftOut); leftOut {
			outcome.LeftOut[candidate.Entry] = domain.LeftOut{
				Reason: domain.WithdrawnStackLeft, Detail: fmt.Sprintf("it is stacked on %s", below),
			}
			continue
		}
		commit, leftOut, err := g.applyCandidate(ctx, worktree, build, candidate, fetched[i])
		if err != nil {
			return outcome, err
		}
		if leftOut != nil {
			outcome.LeftOut[candidate.Entry] = *leftOut
			continue
		}
		outcome.EntryCommits[candidate.Entry] = commit
		outcome.Applied = append(outcome.Applied, candidate.Entry)
		outcome.Candidate = commit
		slog.Info("applied entry", "style", string(build.Style), "batch", build.Batch, "entry", int(candidate.Entry), "commit", commit.Short())
	}
	return outcome, nil
}

// stackedOnLeftOut is the pull request a candidate is stacked on, when that
// one was left out of this build. The candidate's own change may well apply
// without it, and would then land ahead of the pull request it is stacked on.
func stackedOnLeftOut(build domain.BuildBatch, candidate domain.BatchCandidate,
	leftOut map[domain.PullRequestNumber]domain.LeftOut,
) (domain.PullRequestNumber, bool) {
	for _, below := range build.Candidates {
		if _, out := leftOut[below.Entry]; out && below.Head == candidate.StackedOn {
			return below.Entry, true
		}
	}
	return 0, false
}

// fetchedHeads is the head the fetch found for each candidate's pull request,
// in the candidates' order. One git process answers for them all.
func (g *Repository) fetchedHeads(ctx context.Context, candidates []domain.BatchCandidate) ([]domain.CommitSHA, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	args := []string{"rev-parse"}
	for _, candidate := range candidates {
		args = append(args, pullRequestRef(candidate.Entry))
	}
	output, err := g.run(ctx, "", nil, args...)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(output, "\n")
	if len(lines) != len(candidates) {
		return nil, fmt.Errorf("git named %d commits for %d pull requests", len(lines), len(candidates))
	}
	heads := make([]domain.CommitSHA, len(lines))
	for i, line := range lines {
		heads[i] = domain.CommitSHA(line)
	}
	return heads, nil
}

// applyCandidate makes one candidate's entry commit on the worktree's HEAD,
// or says why it is left out, leaving the worktree as it found it. fetched is
// the head its pull request has now.
func (g *Repository) applyCandidate(ctx context.Context, worktree string, build domain.BuildBatch,
	candidate domain.BatchCandidate, fetched domain.CommitSHA,
) (domain.CommitSHA, *domain.LeftOut, error) {
	if fetched != candidate.Head {
		return "", &domain.LeftOut{
			Reason: domain.WithdrawnNewPush,
			Detail: fmt.Sprintf("queued at %s, now at %s", candidate.Head.Short(), fetched.Short()),
		}, nil
	}
	if build.Style == domain.MergeLanding && g.succeeds(ctx, worktree, "merge-base", "--is-ancestor", string(candidate.Head), "HEAD") {
		// Everything it has is already in the batch: nothing to merge.
		return "", &domain.LeftOut{Reason: domain.EvictedNoChanges}, nil
	}
	leftOut, err := g.stage(ctx, worktree, build, candidate)
	if err != nil {
		return "", nil, err
	}
	if leftOut != nil {
		// Whatever was applied before it was found wanting is taken back.
		if _, err := g.run(ctx, worktree, nil, "reset", "--hard", "--quiet", "HEAD"); err != nil {
			return "", nil, err
		}
		return "", leftOut, nil
	}
	commit, err := g.commitEntry(ctx, worktree, build.Style, candidate)
	return commit, nil, err
}

// stage applies a candidate's change to the worktree and its index without
// committing it, and says why it cannot be an entry commit, if it cannot.
func (g *Repository) stage(ctx context.Context, worktree string, build domain.BuildBatch, candidate domain.BatchCandidate) (*domain.LeftOut, error) {
	apply, err := g.applyCommand(ctx, build.Style, candidate)
	if err != nil {
		return nil, err
	}
	if _, err := g.run(ctx, worktree, identity(), apply...); err != nil {
		if ctx.Err() != nil {
			// Git was stopped, which says nothing of whether the entry applies.
			return nil, err
		}
		slog.Info("entry does not apply", "batch", build.Batch, "entry", int(candidate.Entry), "error", err)
		return g.conflict(ctx, worktree, build, candidate), nil
	}
	changed, err := g.changedPaths(ctx, worktree, "--cached")
	if err != nil {
		return nil, err
	}
	if len(changed) == 0 {
		return &domain.LeftOut{Reason: domain.EvictedNoChanges}, nil
	}
	if workflows := workflowPaths(changed); len(workflows) > 0 && !g.CanPushWorkflows {
		return &domain.LeftOut{Reason: domain.EvictedWorkflowChange, Detail: namePaths(workflows)}, nil
	}
	return nil, nil
}

// applyCommand is the git command that applies a candidate without
// committing it, so that what it changes can be checked first.
func (g *Repository) applyCommand(ctx context.Context, style domain.LandingStyle, candidate domain.BatchCandidate) ([]string, error) {
	head := string(candidate.Head)
	switch {
	case style == domain.MergeLanding:
		return []string{"merge", "--no-ff", "--no-commit", "--quiet", head}, nil
	case style == domain.SquashLanding && candidate.StackedOn != "":
		// Its change is what it adds to the entry it is stacked on, which
		// may have landed as a squash its history does not contain: pick
		// that change alone.
		change, err := g.stackedChange(ctx, candidate)
		if err != nil {
			return nil, err
		}
		return []string{"cherry-pick", "--no-commit", change}, nil
	default:
		return []string{"merge", "--squash", "--quiet", head}, nil
	}
}

// conflict is why a candidate that did not apply is left out: the files in
// conflict in the worktree, and what it conflicts with.
func (g *Repository) conflict(ctx context.Context, worktree string, build domain.BuildBatch, candidate domain.BatchCandidate) *domain.LeftOut {
	files := "unknown files"
	if conflicted, _ := g.changedPaths(ctx, worktree, "--diff-filter=U"); len(conflicted) > 0 {
		files = namePaths(conflicted)
	}
	return &domain.LeftOut{
		Reason: domain.EvictedConflict,
		Detail: fmt.Sprintf("conflicts with %s in %s", g.conflictsWith(ctx, build, candidate), files),
	}
}

// conflictsWith names what a candidate that did not apply conflicts with, so
// that its author knows whether rebasing now would help. One that merges
// with the batch base alone conflicts only with entries ahead of it in this
// batch; one that merges with the base head, with a batch ahead that has not
// landed. Either needs a rebase once those land, not before. Only what does
// not merge with the base head conflicts with the base branch.
func (g *Repository) conflictsWith(ctx context.Context, build domain.BuildBatch, candidate domain.BatchCandidate) string {
	switch {
	case g.merges(ctx, build.BatchBase, candidate.Head):
		return "pull requests ahead of it in this batch"
	case build.BaseHead != "" && build.BaseHead != build.BatchBase && g.merges(ctx, build.BaseHead, candidate.Head):
		return "pull requests in the batches ahead of it"
	default:
		return "the base branch"
	}
}

// merges reports whether two commits merge without a conflict. Nothing is
// checked out: the merge is made in the object store alone.
func (g *Repository) merges(ctx context.Context, ours, theirs domain.CommitSHA) bool {
	return g.succeeds(ctx, "", "merge-tree", "--write-tree", string(ours), string(theirs))
}

// workflowPaths is the paths among changed that are workflows.
func workflowPaths(changed []string) []string {
	var workflows []string
	for _, path := range changed {
		if strings.HasPrefix(path, workflowsDir) {
			workflows = append(workflows, path)
		}
	}
	return workflows
}

// changedPaths is the paths git diff names in the worktree with args, each
// exactly as it is in the tree: separated by NULs, git neither quotes a path
// nor leaves one to be split on its spaces. A rename is named as the path it
// removes and the path it adds: git would otherwise name only the new one, and
// a workflow moved out of its directory would not be seen to change it.
func (g *Repository) changedPaths(ctx context.Context, worktree string, args ...string) ([]string, error) {
	output, err := g.output(ctx, worktree, nil, append([]string{"diff", "--name-only", "-z", "--no-renames"}, args...)...)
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

// stackedChange is a commit holding what a stacked candidate adds to the
// entry it is stacked on: its tree, on the commit the two last shared.
func (g *Repository) stackedChange(ctx context.Context, candidate domain.BatchCandidate) (string, error) {
	shared, err := g.run(ctx, "", nil, "merge-base", string(candidate.Head), string(candidate.StackedOn))
	if err != nil {
		return "", fmt.Errorf("finding where %s left the entry it is stacked on: %w", candidate.Entry, err)
	}
	change, err := g.run(ctx, "", identity(), "commit-tree", string(candidate.Head)+"^{tree}", "-p", shared,
		"-m", "stacked change of "+candidate.Entry.String())
	if err != nil {
		return "", fmt.Errorf("isolating %s's stacked change: %w", candidate.Entry, err)
	}
	return change, nil
}

// commitEntry commits the applied candidate and returns its entry commit: as
// its author when squashed, as the queue when merged (the merged commits keep
// their authors).
func (g *Repository) commitEntry(ctx context.Context, worktree string, style domain.LandingStyle, candidate domain.BatchCandidate) (domain.CommitSHA, error) {
	env := identity()
	message := MergeCommitMessage(candidate)
	if style != domain.MergeLanding {
		author, err := g.run(ctx, "", nil, "log", "-1", "--format=%an%x00%ae", string(candidate.Head))
		if err != nil {
			return "", err
		}
		// A head commit made by hand can name no author, which git refuses
		// to commit as: the entry commit is then the queue's own, rather
		// than a build that fails for every entry, every reconcile.
		if name, email, _ := strings.Cut(author, "\x00"); namesSomeone(name) {
			env = append(env, "GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email)
		}
		message = EntryCommitMessage(candidate)
	}
	// Whitespace only: a body line starting with # is kept, as GitHub keeps
	// it. The message is given on standard input, not as an argument: a
	// failed commit would otherwise put a whole pull request body into its
	// error, and so into the log and the job summary.
	args := []string{"commit", "--quiet", "--no-verify", "--cleanup=whitespace", "--file=-"}
	commit := g.command(ctx, worktree, env, args...)
	commit.Stdin = strings.NewReader(message)
	if _, err := capture(ctx, commit, args); err != nil {
		return "", err
	}
	head, err := g.run(ctx, worktree, nil, "rev-parse", "HEAD")
	return domain.CommitSHA(head), err
}

// namesSomeone reports whether git commits as an author of this name: it
// refuses one with nothing but control characters, spaces and the punctuation
// it strips from the ends of a name (crud, in git's ident.c).
func namesSomeone(name string) bool {
	return strings.ContainsFunc(name, func(r rune) bool {
		return r > ' ' && !strings.ContainsRune(`.,:;<>"\'`, r)
	})
}
