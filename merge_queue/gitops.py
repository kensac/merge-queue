"""Build a batch branch: one squashed commit per pull request, on a base.

Each pull request becomes the commit a GitHub squash merge would have made:
its title with the number as the subject, its body as the message, its head
commit's author as the author. Landing the batch by fast-forward then puts
exactly these commits on main, one per pull request.

The build happens in a throwaway worktree, so it never touches the checkout
it runs from, and a pull request's files are only ever merged, never run.
"""

from __future__ import annotations

import logging
import os
import shutil
import subprocess
import tempfile
from collections.abc import Sequence
from dataclasses import dataclass
from pathlib import Path

from tools.merge_queue.engine import BuildResult
from tools.merge_queue.model import Reason

log = logging.getLogger(__name__)

WORKFLOWS_DIR = ".github/workflows/"
COMMITTER = ("github-actions[bot]", "41898282+github-actions[bot]@users.noreply.github.com")
# A squash merge needs an identity even though it commits nothing, and a fresh
# runner has none configured.
IDENTITY = {
    "GIT_AUTHOR_NAME": COMMITTER[0],
    "GIT_AUTHOR_EMAIL": COMMITTER[1],
    "GIT_COMMITTER_NAME": COMMITTER[0],
    "GIT_COMMITTER_EMAIL": COMMITTER[1],
}


@dataclass(frozen=True)
class Candidate:
    number: int
    head: str
    title: str
    body: str


class GitError(RuntimeError):
    pass


class Git:
    def __init__(self, repo: Path, remote: str = "origin") -> None:
        self.repo = repo
        self.remote = remote

    def run(self, *args: str, cwd: Path | None = None, check: bool = True, env=None) -> str:
        completed = subprocess.run(  # noqa: S603 - arguments are built here, not taken from input
            ["git", *args],  # noqa: S607
            cwd=cwd or self.repo,
            capture_output=True,
            text=True,
            env={**os.environ, **(env or {})},
            check=False,
        )
        if check and completed.returncode != 0:
            raise GitError(f"git {' '.join(args)} failed: {completed.stderr.strip()}")
        return completed.stdout.strip()

    def ok(self, *args: str, cwd: Path | None = None) -> bool:
        completed = subprocess.run(  # noqa: S603
            ["git", *args],  # noqa: S607
            cwd=cwd or self.repo,
            capture_output=True,
            check=False,
        )
        return completed.returncode == 0

    def fetch(self, refspecs: Sequence[str]) -> None:
        if refspecs:
            self.run("fetch", "--no-tags", "--quiet", self.remote, *refspecs)

    def has(self, sha: str) -> bool:
        return self.ok("cat-file", "-e", f"{sha}^{{commit}}")

    def push(self, sha: str, branch: str) -> None:
        self.run("push", "--force", "--quiet", self.remote, f"{sha}:refs/heads/{branch}")

    def contains(self, ancestor: str, descendant: str) -> bool:
        return self.ok("merge-base", "--is-ancestor", ancestor, descendant)


def pr_ref(number: int) -> str:
    return f"refs/merge-queue/pr/{number}"


def message(candidate: Candidate) -> str:
    subject = f"{candidate.title.strip()} (#{candidate.number})"
    body = candidate.body.replace("\r\n", "\n").strip()
    return f"{subject}\n\n{body}\n" if body else f"{subject}\n"


def build(
    git: Git,
    base: str,
    candidates: Sequence[Candidate],
    *,
    can_push_workflows: bool,
) -> BuildResult:
    """Squash each candidate onto `base` in order, skipping what cannot apply."""
    refspecs = [f"+refs/pull/{c.number}/head:{pr_ref(c.number)}" for c in candidates]
    if not git.has(base):
        refspecs.append(base)
    git.fetch(refspecs)
    workdir = Path(tempfile.mkdtemp(prefix="merge-queue-"))
    try:
        git.run("worktree", "add", "--detach", "--quiet", str(workdir), base)
        return _squash_all(git, workdir, base, candidates, can_push_workflows)
    finally:
        git.run("worktree", "remove", "--force", str(workdir), check=False)
        shutil.rmtree(workdir, ignore_errors=True)


def _squash_all(
    git: Git,
    workdir: Path,
    base: str,
    candidates: Sequence[Candidate],
    can_push_workflows: bool,
) -> BuildResult:
    commits: dict[int, str] = {}
    skipped: dict[int, tuple[Reason, str]] = {}
    for candidate in candidates:
        fetched = git.run("rev-parse", pr_ref(candidate.number))
        if fetched != candidate.head:
            skipped[candidate.number] = (
                Reason.NEW_PUSH,
                f"queued at {candidate.head[:7]}, now at {fetched[:7]}",
            )
            continue
        merge = subprocess.run(  # noqa: S603
            ["git", "merge", "--squash", "--quiet", candidate.head],  # noqa: S607
            cwd=workdir,
            capture_output=True,
            text=True,
            env={**os.environ, **IDENTITY},
            check=False,
        )
        if merge.returncode != 0:
            log.info(
                "#%d does not apply: %s", candidate.number, (merge.stdout + merge.stderr).strip()
            )
            conflicted = git.run("diff", "--name-only", "--diff-filter=U", cwd=workdir)
            git.run("reset", "--hard", "--quiet", "HEAD", cwd=workdir)
            files = ", ".join(conflicted.split()) or "unknown files"
            # Tell the author whether rebasing now would help: a pull request
            # that applies to the base alone only conflicts with pull
            # requests ahead of it, and needs a rebase once those land.
            alone = git.ok("merge-tree", "--write-tree", base, candidate.head)
            where = "pull requests ahead of it in this batch" if alone else "main"
            skipped[candidate.number] = (
                Reason.CONFLICT,
                f"conflicts with {where} in {files}",
            )
            continue
        changed = git.run("diff", "--cached", "--name-only", cwd=workdir).split()
        if not changed:
            git.run("reset", "--hard", "--quiet", "HEAD", cwd=workdir)
            skipped[candidate.number] = (Reason.NO_CHANGES, "")
            continue
        touched = [path for path in changed if path.startswith(WORKFLOWS_DIR)]
        if touched and not can_push_workflows:
            git.run("reset", "--hard", "--quiet", "HEAD", cwd=workdir)
            skipped[candidate.number] = (Reason.WORKFLOW_CHANGE, ", ".join(touched))
            continue
        name, email = git.run("log", "-1", "--format=%an%x00%ae", candidate.head).split("\0")
        git.run(
            "commit",
            "--quiet",
            "--no-verify",
            # Whitespace only: a body line starting with # is kept, as a
            # GitHub squash merge keeps it.
            "--cleanup=whitespace",
            f"--message={message(candidate)}",
            cwd=workdir,
            env={**IDENTITY, "GIT_AUTHOR_NAME": name, "GIT_AUTHOR_EMAIL": email},
        )
        commits[candidate.number] = git.run("rev-parse", "HEAD", cwd=workdir)
        log.info("squashed #%d as %s", candidate.number, commits[candidate.number][:7])
    head = git.run("rev-parse", "HEAD", cwd=workdir)
    return BuildResult(head=head if commits else base, commits=commits, skipped=skipped)
