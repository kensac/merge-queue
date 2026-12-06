"""Comment commands run outside the queue's concurrency group, and what they do there."""

from __future__ import annotations

import re
from pathlib import Path

from merge_queue import config, setup
from merge_queue.__main__ import handle_command
from merge_queue.model import CheckReport, Entry, PullRequest, State, Verdict
from merge_queue.runner import Repo, RunContext
from merge_queue.store import MemoryStore

ROOT = Path(__file__).resolve().parents[1]
CONFIG = config.parse({"checks": {"workflows": ["ci.yml"]}})


class FakeGitHub:
    repository = "o/r"

    def __init__(self) -> None:
        self.posts: list[tuple[str, dict]] = []

    def repo(self, path: str) -> str:
        return path

    def post(self, path: str, body: dict) -> dict:
        self.posts.append((path, body))
        return {}

    def delete(self, path: str) -> None:
        self.posts.append((path, {"delete": True}))


def _context(state: State | None = None) -> tuple[RunContext, FakeGitHub]:
    api = FakeGitHub()
    repo = Repo(api, api, CONFIG, dry_run=False)  # type: ignore[arg-type]
    ctx = RunContext(
        config=CONFIG,
        repo=repo,
        store=MemoryStore(state),
        git=None,  # type: ignore[arg-type]
        can_push_workflows=False,
        pushes_trigger_workflows=False,
    )
    return ctx, api


def _event(body: str, *, labels=(), association: str = "OWNER") -> dict:
    return {
        "issue": {
            "number": 7,
            "pull_request": {},
            "labels": [{"name": name} for name in labels],
        },
        "comment": {"id": 99, "body": body, "author_association": association},
    }


def test_a_queue_command_becomes_its_label_and_dispatches_a_reconcile():
    ctx, api = _context()
    handle_command(ctx, _event("/queue hotfix"), "merge-queue.yml")
    assert api.posts == [
        ("/issues/7/labels", {"labels": ["ready-to-merge:hotfix"]}),
        ("/issues/comments/99/reactions", {"content": "+1"}),
        ("/actions/workflows/merge-queue.yml/dispatches", {"ref": "main"}),
    ]


def test_dequeue_removes_only_the_labels_present_and_dispatches():
    ctx, api = _context()
    handle_command(ctx, _event("/queue dequeue", labels=("ready-to-merge", "bug")), "q.yml")
    assert api.posts == [
        ("/issues/7/labels/ready-to-merge", {"delete": True}),
        ("/issues/comments/99/reactions", {"content": "+1"}),
        ("/actions/workflows/q.yml/dispatches", {"ref": "main"}),
    ]


def test_a_command_that_changes_no_label_dispatches_nothing():
    ctx, api = _context()
    handle_command(ctx, _event("/queue dequeue"), "q.yml")
    handle_command(ctx, _event("/queue status"), "q.yml")
    assert [path for path, _ in api.posts] == ["/issues/comments/99/reactions"] * 2


def test_status_rewrites_the_comment_from_the_saved_state_without_saving_it():
    state = State()
    state.entries[7] = Entry(7, "h7", "2026-01-01T00:00:00", status_digest="old")
    ctx, _ = _context(state)
    store = ctx.store
    assert isinstance(store, MemoryStore)
    saved = (store.version, store.data)
    written: list[tuple[int, str]] = []
    ctx.repo.required = list  # type: ignore[method-assign]
    ctx.repo.pull_requests = lambda numbers, required: {  # type: ignore[method-assign]
        7: PullRequest(
            number=7,
            head="h7",
            state="OPEN",
            draft=False,
            base="main",
            labels=frozenset({"ready-to-merge"}),
            title="Change",
            body="",
            author="someone",
            head_ref="branch",
            head_repo="o/r",
            checks=CheckReport(Verdict.SUCCESS),
        )
    }
    ctx.repo.comment = lambda number, comment_id, body: written.append((number, body))  # type: ignore[method-assign]
    ctx.repo.commit_status = lambda *args, **kwargs: None  # type: ignore[method-assign]
    handle_command(ctx, _event("/queue status"), "q.yml")
    assert len(written) == 1
    assert written[0][0] == 7
    assert "Queued, position 1 of 1" in written[0][1]
    assert (store.version, store.data) == saved


def test_an_unauthorised_command_changes_nothing():
    ctx, api = _context()
    handle_command(ctx, _event("/queue", association="NONE"), "q.yml")
    assert api.posts == []


# the calling workflow -------------------------------------------------------


def _jobs(text: str) -> dict[str, str]:
    """Each job's block of the workflow, by name."""
    body = text[text.index("\njobs:\n") :]
    parts = re.split(r"^  ([\w-]+):\n", body, flags=re.M)
    return dict(zip(parts[1::2], parts[2::2], strict=True))


def test_the_example_applies_comments_outside_the_queues_concurrency_group():
    text = (ROOT / "examples/merge-queue.yml").read_text()
    head = text[: text.index("\njobs:\n")]
    assert not re.search(r"^concurrency:", head, re.M)
    jobs = _jobs(text)
    commands = [name for name, block in jobs.items() if "mode: command" in block]
    assert commands == ["command"]
    assert "issue_comment" in jobs["command"]
    assert "concurrency:" not in jobs["command"]
    assert "group: merge-queue" in jobs["reconcile"]
    assert "issue_comment" not in jobs["reconcile"]


def test_a_caller_that_receives_comments_without_command_mode_is_a_problem(tmp_path):
    caller = (ROOT / "examples/merge-queue.yml").read_text().replace("mode: command", "")
    path = tmp_path / ".github/workflows/merge-queue.yml"
    path.parent.mkdir(parents=True)
    path.write_text(caller)
    (path.parent / "ci.yml").write_text("on: pull_request\n")
    assert setup.problems(tmp_path, CONFIG, path) == [
        ".github/workflows/merge-queue.yml triggers on issue_comment and runs no step "
        "with `mode: command` to apply comment commands"
    ]
