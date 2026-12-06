"""Command line for the merge queue.

    python -m merge_queue run [--dry-run]   one reconcile run
    python -m merge_queue event             reconcile for an Actions event
    python -m merge_queue command           apply the /queue command in an issue_comment event
    python -m merge_queue check-setup       check the calling repository's wiring

Locally the token comes from `gh auth token`; on Actions from GITHUB_TOKEN.
MERGE_QUEUE_TOKEN, when set, is used only to open each batch's pull request,
because a pull request the workflow token opens starts no CI. Pushing batches
and moving main stay with the workflow token, which branch protection judges.
"""

from __future__ import annotations

import argparse
import json
import logging
import os
import subprocess
import sys
import time
from pathlib import Path

from merge_queue import commands, gitops, setup
from merge_queue import config as config_module
from merge_queue.github import GitHub, GitHubError
from merge_queue.model import Verdict
from merge_queue.runner import Repo, RunContext, reconcile, refresh_status
from merge_queue.store import BranchStore, Conflict

log = logging.getLogger("merge_queue")


def _token() -> str:
    token = os.environ.get("GITHUB_TOKEN") or os.environ.get("GH_TOKEN")
    if token:
        return token
    return subprocess.run(
        ["gh", "auth", "token"],  # noqa: S607
        capture_output=True,
        text=True,
        check=True,
    ).stdout.strip()


def _repository() -> str:
    if os.environ.get("GITHUB_REPOSITORY"):
        return os.environ["GITHUB_REPOSITORY"]
    return subprocess.run(
        ["gh", "repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner"],  # noqa: S607
        capture_output=True,
        text=True,
        check=True,
    ).stdout.strip()


def build_context(dry_run: bool, config_path: Path) -> RunContext:
    config = config_module.load(config_path)
    repository = _repository()
    token = _token()
    api = GitHub(token, repository)
    on_actions = os.environ.get("GITHUB_ACTIONS") == "true"
    # MERGE_QUEUE_TOKEN opens batch pull requests and nothing else: its events
    # start workflows, which the workflow token's do not. It has no write
    # access to contents, so it can never push to main. On Actions every push
    # and every landing is the workflow token's. Off Actions the token is a
    # person's, which opens pull requests and pushes, and never lands.
    pr_token = os.environ.get("MERGE_QUEUE_TOKEN")
    pr_api = GitHub(pr_token, repository) if pr_token else api
    repo = Repo(api, pr_api, config, dry_run)
    repo.can_open_pull_requests = bool(pr_token) or not on_actions
    repo.may_land = on_actions
    return RunContext(
        config=config,
        repo=repo,
        store=BranchStore(api, config.state_branch, config.state_path),
        git=gitops.Git(Path.cwd()),
        can_push_workflows=not on_actions,
        pushes_trigger_workflows=not on_actions,
    )


def handle_command(ctx: RunContext, event: dict, workflow: str | None) -> None:
    """Apply the /queue command in an issue_comment event, if it is one.

    A command's intent is only in its event until it is a label, so this runs
    in a job outside the queue's concurrency group, where GitHub keeps one
    pending run and cancels the rest: a superseded run would lose it. Changing
    a label needs no serialising, and once it is a label any reconcile sees
    it. A label the workflow token changes starts no workflow, so a change
    dispatches `workflow`, the calling one, to reconcile it now rather than at
    the next scheduled run.
    """
    issue = event.get("issue", {})
    comment = event.get("comment", {})
    if "pull_request" not in issue:
        return
    number = issue["number"]
    try:
        command = commands.parse(comment.get("body", ""))
    except commands.UnknownCommand as error:
        reply = str(error)
        ctx.repo.write(
            f"reply to an unknown command on #{number}",
            lambda: ctx.repo.api.post(
                ctx.repo.api.repo(f"/issues/{number}/comments"), {"body": reply}
            ),
        )
        return
    if command is None:
        return
    association = comment.get("author_association", "")
    if not commands.authorised(association, ctx.config):
        log.warning(
            "ignoring /queue from %s (%s)", comment.get("user", {}).get("login"), association
        )
        return
    change = commands.label_change(command, ctx.config)
    # Adding a label it already has changes nothing, so the add is not
    # filtered by the labels the event saw, which may be out of date.
    remove = set(change.remove) & {label["name"] for label in issue.get("labels", [])}
    ctx.repo.add_labels(number, change.add)
    ctx.repo.remove_labels(number, remove)
    if command is commands.Command.STATUS:
        refresh_status(ctx, number)
    ctx.repo.write(
        f"acknowledge /queue {command.value} on #{number}",
        lambda: ctx.repo.api.post(
            ctx.repo.api.repo(f"/issues/comments/{comment['id']}/reactions"), {"content": "+1"}
        ),
    )
    if change.add or remove:
        dispatch(ctx, workflow)


def dispatch(ctx: RunContext, workflow: str | None) -> bool:
    """Start a run of the calling workflow on the base. A dispatch made with
    the workflow token starts a run, unlike its pushes, pull requests and
    labels."""
    if workflow is None:
        log.error("cannot tell which workflow to dispatch: GITHUB_WORKFLOW_REF is not set")
        return False
    ctx.repo.write(
        f"dispatch the next merge queue run of {workflow}",
        lambda: ctx.repo.api.post(
            ctx.repo.api.repo(f"/actions/workflows/{workflow}/dispatches"),
            {"ref": ctx.config.base},
        ),
    )
    return True


def _workflow_name() -> str | None:
    workflow = setup.calling_workflow(Path.cwd())
    return workflow.name if workflow else None


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="python -m merge_queue")
    parser.add_argument("action", choices=["run", "event", "command", "check-setup"])
    parser.add_argument(
        "--dry-run", action="store_true", help="log every write instead of making it"
    )
    parser.add_argument("--config", type=Path, default=config_module.DEFAULT_PATH)
    parser.add_argument(
        "--assume-labelled",
        default="",
        metavar="N,N",
        help="with --dry-run: plan as if these pull requests carried the queue label",
    )
    parser.add_argument(
        "--watch-minutes",
        type=float,
        default=0,
        help="keep reconciling while a batch is in flight, for up to this long",
    )
    args = parser.parse_args(argv)
    if args.assume_labelled and not args.dry_run:
        parser.error("--assume-labelled only makes sense with --dry-run")
    logging.basicConfig(level=logging.INFO, format="%(levelname)s %(name)s: %(message)s")
    if args.action == "check-setup":
        return check_setup(args.config)
    ctx = build_context(args.dry_run, args.config)
    ctx.repo.assume_labelled = frozenset(
        int(n) for n in args.assume_labelled.split(",") if n.strip()
    )
    event_name = os.environ.get("GITHUB_EVENT_NAME")
    if args.action == "command":
        if event_name != "issue_comment":
            log.error("command handles issue_comment events, not %s", event_name)
            return 1
        event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
        try:
            handle_command(ctx, event, _workflow_name())
        except GitHubError as error:
            log.error("%s", error)
            return 1
        return 0
    if args.action == "event" and event_name == "issue_comment":
        log.warning(
            "comment commands are applied by `command` in a job outside the queue's "
            "concurrency group; this run only reconciles"
        )
    status = run_once(ctx, args.dry_run)
    if not args.watch_minutes or args.dry_run:
        return status
    deadline = time.monotonic() + args.watch_minutes * 60
    while in_flight(ctx) and time.monotonic() < deadline:
        wait_for_first_batch(ctx, deadline)
        ctx = build_context(False, args.config)
        status = max(status, run_once(ctx, False))
    if in_flight(ctx) and ctx.repo.may_land:
        # Hand the watch to a fresh run before this job's timeout, so the
        # queue never depends on the schedule firing.
        if not dispatch(ctx, _workflow_name()):
            return 1
    return status


def check_setup(config_path: Path) -> int:
    root = Path.cwd()
    try:
        config = config_module.load(root / config_path)
    except (OSError, config_module.ConfigError) as error:
        print(f"Error: {config_path}: {error}")
        return 1
    found = setup.problems(root, config, setup.calling_workflow(root))
    for line in found:
        print(f"Error: {line}")
    return 1 if found else 0


# Polling while a batch is in flight. Thirty seconds between polls: each poll
# is two API calls (the head's check runs and statuses), about 240 an hour,
# well inside the workflow token's 1,000 requests an hour per repository with
# room for the reconciles. A full reconcile at least every five minutes:
# events that arrive meanwhile wait behind this run in its concurrency group,
# and five minutes is the schedule's interval they would otherwise wait for.
POLL_SECONDS = 30
RECONCILE_SECONDS = 300


def in_flight(ctx: RunContext) -> bool:
    state, _ = ctx.store.load()
    return bool(state.batches)


def wait_for_first_batch(ctx: RunContext, deadline: float) -> None:
    """Return when the first batch's checks finish, five minutes pass, or time runs out."""
    state, _ = ctx.store.load()
    if not state.batches:
        return
    head = state.batches[0].head
    required = ctx.repo.required()
    until = min(deadline, time.monotonic() + RECONCILE_SECONDS)
    while time.monotonic() < until:
        time.sleep(POLL_SECONDS)
        if ctx.repo.report(head, required).verdict is not Verdict.PENDING:
            return


def run_once(ctx: RunContext, dry_run: bool) -> int:
    try:
        plan = reconcile(ctx)
    except Conflict as error:
        # Another run saved first. Everything this run did is idempotent; the
        # next run reconciles from the state that won.
        log.warning("state changed under this run, leaving it to the next: %s", error)
        return 0
    except GitHubError as error:
        log.error("%s", error)
        return 1
    print(f"Required checks: {', '.join(plan.required)}")
    print(f"Concurrent batches: {plan.capacity} ({plan.capacity_reason})")
    print("Decisions:" if plan.effects else "Decisions: none")
    for line in plan.effects:
        print(f"  - {line}")
    for branch in plan.waiting:
        print(f"Waiting: {branch} needs a pull request into the base to start its checks")
    for line in plan.errors:
        print(f"Error: {line}")
    print("Writes:" if plan.writes else "Writes: none")
    for line in plan.writes:
        print(f"  - {'would ' if dry_run else ''}{line}")
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a") as handle:
            handle.write("## Merge queue\n\n")
            handle.write(f"Required checks: {', '.join(plan.required)}\n\n")
            handle.write(f"Concurrent batches: {plan.capacity} ({plan.capacity_reason})\n\n")
            for line in plan.effects or ["no decisions"]:
                handle.write(f"- {line}\n")
            for branch in plan.waiting:
                handle.write(f"\n**Waiting:** `{branch}` needs a pull request into the base\n")
            for line in plan.errors:
                handle.write(f"\n**Error:** {line}\n")
    return 1 if plan.errors else 0


if __name__ == "__main__":
    sys.exit(main())
