"""Which checks are required, and whether a commit has passed them.

Required checks are discovered, not hardcoded: branch protection is read
through whichever endpoint the token can see, rulesets are added, and the
configured fallback is used only when nothing could be read. An empty set is
an error, never a pass: a queue that thinks nothing is required would land
anything.
"""

from __future__ import annotations

import logging
from collections.abc import Callable, Iterable, Sequence
from dataclasses import dataclass

from tools.merge_queue.model import CheckReport, Verdict

log = logging.getLogger(__name__)


@dataclass(frozen=True)
class RequiredCheck:
    """A required context, and the app that must report it when protection says so."""

    context: str
    app_id: int | None = None


@dataclass(frozen=True)
class Context:
    """One check run or commit status on a commit.

    `state` is success, pending, failure or cancelled. `order` sorts runs of
    the same name so the newest wins: a rerun replaces the run before it.
    """

    name: str
    state: str
    app_id: int | None = None
    url: str = ""
    order: tuple = ()


class DiscoveryError(RuntimeError):
    pass


def check_run_state(status: str, conclusion: str | None) -> str:
    status = status.lower()
    if status != "completed":
        return "pending"
    conclusion = (conclusion or "").lower()
    if conclusion in ("success", "neutral", "skipped"):
        return "success"
    if conclusion == "cancelled":
        return "cancelled"
    return "failure"


def status_state(state: str) -> str:
    state = state.lower()
    if state == "success":
        return "success"
    if state in ("pending", "expected"):
        return "pending"
    return "failure"


def evaluate(contexts: Iterable[Context], required: Sequence[RequiredCheck]) -> CheckReport:
    """Reduce a commit's contexts to a verdict over the required checks.

    A required check with no run is pending, so a commit nobody has tested is
    never green. A cancelled run is pending too: it judged nothing, and the
    caller decides whether to start another.
    """
    if not required:
        raise DiscoveryError("No required checks: refusing to judge a commit against nothing")
    latest: dict[str, Context] = {}
    for context in contexts:
        for check in required:
            if context.name != check.context:
                continue
            if check.app_id is not None and context.app_id != check.app_id:
                continue
            current = latest.get(check.context)
            if current is None or context.order > current.order:
                latest[check.context] = context
    failing, pending, urls = [], [], {}
    for check in required:
        context = latest.get(check.context)
        if context is None:
            pending.append(check.context)
            continue
        if context.url:
            urls[check.context] = context.url
        if context.state == "failure":
            failing.append(check.context)
        elif context.state != "success":
            pending.append(
                check.context if context.state == "pending" else f"{check.context} (cancelled)"
            )
    if failing:
        verdict = Verdict.FAILURE
    elif pending:
        verdict = Verdict.PENDING
    else:
        verdict = Verdict.SUCCESS
    return CheckReport(verdict, tuple(failing), tuple(pending), urls)


# A source reads required checks for a branch through one API. It returns None
# when the token cannot see that API (so the next source is tried), and a
# possibly empty list when it could.
Source = Callable[[str], "list[RequiredCheck] | None"]


def discover(
    branch: str,
    sources: Sequence[str],
    registry: dict[str, Source],
    fallback: Sequence[str],
) -> list[RequiredCheck]:
    """Union the required checks every readable source reports.

    Classic protection is readable through two endpoints (`protection` needs
    admin, `branch` does not always include it), so the first of those that
    answers is used, then rulesets are added on top: both apply to a push.
    """
    found: dict[str, RequiredCheck] = {}
    classic_seen = False
    for name in sources:
        if name not in registry:
            raise DiscoveryError(f"Unknown check source {name!r}; known: {sorted(registry)}")
        if name in ("protection", "branch") and classic_seen:
            continue
        result = registry[name](branch)
        if result is None:
            log.info("check source %s: not readable with this token", name)
            continue
        log.info("check source %s: %s", name, [check.context for check in result] or "none")
        if name in ("protection", "branch"):
            classic_seen = True
        for check in result:
            existing = found.get(check.context)
            if existing is None or (existing.app_id is None and check.app_id is not None):
                found[check.context] = check
    if not found and fallback:
        log.warning("no source reported required checks; using the configured fallback")
        found = {name: RequiredCheck(name) for name in fallback}
    if not found:
        raise DiscoveryError(
            f"Could not discover any required check for {branch}; "
            "set [checks] fallback in .github/merge-queue.toml"
        )
    return sorted(found.values(), key=lambda check: check.context)


def from_protection(payload: dict) -> list[RequiredCheck]:
    """Parse a `required_status_checks` object from either protection endpoint."""
    checks = payload.get("checks")
    if checks:
        return [RequiredCheck(item["context"], item.get("app_id")) for item in checks]
    return [RequiredCheck(context) for context in payload.get("contexts", [])]


def from_rules(rules: list[dict]) -> list[RequiredCheck]:
    found = []
    for rule in rules:
        if rule.get("type") != "required_status_checks":
            continue
        for item in rule.get("parameters", {}).get("required_status_checks", []):
            found.append(RequiredCheck(item["context"], item.get("integration_id")))
    return found
