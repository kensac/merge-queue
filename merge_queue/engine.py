"""The queue's state machine, free of I/O.

Each run calls, in order:

1. `sync`: reconcile entries with what the pull requests now say (labels,
   heads, drafts, their own checks). Enqueues, dequeues, and drops any batch a
   departing entry was in.
2. `advance`: walk the batch chain from the front. Land a green first batch
   (through the `land` callback, which may be refused), bisect a failed one,
   drop a chain whose base main has moved away from.
3. `preempt`, then `next_batch` / `record_build` in a loop: form new batches
   while there is capacity and something is ready.
4. `views`: what each queued pull request's status should say.

Every function mutates the state it is given and returns the effects for the
runner to perform. Nothing here talks to GitHub or git.
"""

from __future__ import annotations

import math
import re
from collections.abc import Callable, Iterable
from dataclasses import dataclass, field

from merge_queue.config import Config
from merge_queue.model import (
    Batch,
    CheckReport,
    Entry,
    PullRequest,
    Reason,
    State,
    Verdict,
)
from merge_queue.policy import FormationPolicy, OrderingPolicy

# Effects -------------------------------------------------------------------


@dataclass(frozen=True)
class Enqueued:
    pr: int


@dataclass(frozen=True)
class Dequeued:
    """A pull request left the queue (or was refused entry) without landing."""

    pr: int
    reason: Reason
    detail: str = ""
    head: str = ""
    comment_id: int | None = None
    remove_labels: bool = True


@dataclass(frozen=True)
class BatchDropped:
    batch: Batch
    why: str


@dataclass(frozen=True)
class Landed:
    batch: Batch
    comment_ids: dict[int, int | None] = field(default_factory=dict)
    heads: dict[int, str] = field(default_factory=dict)


Effect = Enqueued | Dequeued | BatchDropped | Landed


@dataclass
class Observation:
    """What GitHub reports this run.

    `prs` holds every open pull request carrying a queue label and every pull
    request the state mentions, whatever its state now. `reports` holds the
    required-check verdict for each batch's head, by batch id. `landed` names
    batches whose head main already contains: a run that moved main and then
    crashed before saving its state left them behind.
    """

    prs: dict[int, PullRequest]
    main: str
    reports: dict[int, CheckReport] = field(default_factory=dict)
    landed: set[int] = field(default_factory=set)


@dataclass(frozen=True)
class BuildResult:
    """What building a batch produced: a commit per included pull request."""

    head: str
    commits: dict[int, str]
    skipped: dict[int, tuple[Reason, str]] = field(default_factory=dict)


# 1. sync --------------------------------------------------------------------


def priority_of(pr: PullRequest, config: Config) -> int:
    return 1 if config.hotfix_label in pr.labels else 0


def admission_failure(pr: PullRequest, config: Config) -> str | None:
    """The first admission rule the pull request breaks, or None.

    The title and body become the landed commit's message, so a rule against
    what may appear in history is enforced here, before the commit exists.
    """
    text = f"{pr.title}\n{pr.body}"
    for pattern in config.reject_patterns:
        if re.search(pattern, text):
            return f"matches the rule `{pattern}`"
    return None


def _ineligible(pr: PullRequest, config: Config) -> tuple[Reason, str] | None:
    if pr.draft:
        return Reason.DRAFT, ""
    if pr.base != config.base:
        return Reason.WRONG_BASE, f"it targets {pr.base}"
    if pr.checks.verdict is Verdict.FAILURE:
        return Reason.CHECKS_FAILED, describe_failure(pr.checks)
    failure = admission_failure(pr, config)
    if failure:
        return Reason.ADMISSION, failure
    return None


def describe_failure(report: CheckReport) -> str:
    parts = []
    for name in report.failing:
        url = report.urls.get(name)
        parts.append(f"[{name}]({url})" if url else name)
    return "failed: " + ", ".join(parts) if parts else ""


def sync(state: State, observation: Observation, config: Config, now: str) -> list[Effect]:
    effects: list[Effect] = []
    queue_labels = set(config.labels)
    # Dequeued this run: its label is only removed when the effects run, and
    # it must not be enqueued again from that same stale label.
    departed: set[int] = set()
    for number, entry in sorted(state.entries.items()):
        pr = observation.prs.get(number)
        problem: tuple[Reason, str] | None
        if pr is None or pr.state != "OPEN":
            problem = Reason.CLOSED, ""
        elif not pr.labels & queue_labels:
            problem = Reason.UNLABELLED, ""
        elif pr.head != entry.head:
            problem = Reason.NEW_PUSH, f"queued at {entry.head[:7]}, now at {pr.head[:7]}"
        else:
            problem = _ineligible(pr, config)
        if problem is None:
            assert pr is not None
            entry.priority = priority_of(pr, config)
            continue
        open_and_labelled = pr is not None and pr.state == "OPEN" and bool(pr.labels & queue_labels)
        effects += _dequeue(state, number, *problem, remove_labels=open_and_labelled)
        departed.add(number)
    for number, pr in sorted(observation.prs.items()):
        if number in state.entries or number in departed:
            continue
        if pr.state != "OPEN" or not pr.labels & queue_labels:
            continue
        problem = _ineligible(pr, config)
        if problem is not None:
            effects.append(Dequeued(number, problem[0], problem[1], head=pr.head))
            continue
        state.entries[number] = Entry(number, pr.head, now, priority_of(pr, config))
        effects.append(Enqueued(number))
    return effects


def _dequeue(
    state: State, number: int, reason: Reason, detail: str, *, remove_labels: bool = True
) -> list[Effect]:
    effects: list[Effect] = []
    batch = state.batch_of(number)
    if batch is not None:
        effects += drop_from(state, state.batches.index(batch), f"#{number} left the queue")
    entry = state.entries.pop(number)
    effects.append(
        Dequeued(number, reason, detail, entry.head, entry.comment_id, remove_labels=remove_labels)
    )
    return effects


def drop_from(state: State, index: int, why: str) -> list[Effect]:
    """Drop the batch at `index` and every batch built on top of it.

    Their entries stay queued and are batched again on the next formation.
    """
    dropped = state.batches[index:]
    del state.batches[index:]
    return [BatchDropped(batch, why) for batch in dropped]


# 2. advance -----------------------------------------------------------------


def advance(state: State, observation: Observation, land: Callable[[Batch], bool]) -> list[Effect]:
    effects: list[Effect] = []
    main = observation.main
    while state.batches:
        first = state.batches[0]
        if first.id in observation.landed:
            effects.append(_landed(state, first))
            main = first.head
            continue
        if first.base != main:
            effects += drop_from(state, 0, f"main moved to {main[:7]} outside the queue")
            break
        for index in range(1, len(state.batches)):
            if state.batches[index].base != state.batches[index - 1].head:
                effects += drop_from(state, index, "its base is no longer the batch before it")
                break
        report = observation.reports.get(first.id)
        if report is None or report.verdict is Verdict.PENDING:
            break
        if report.verdict is Verdict.FAILURE:
            effects += _bisect(state, first, report)
            break
        if not land(first):
            break
        effects.append(_landed(state, first))
        main = first.head
    # What this run landed is main now: a batch formed after this must build
    # on it, not on the main the run read at the start (batch 6 was built on
    # the main from before batch 5 landed, 2026-11-29).
    observation.main = main
    return effects


def _landed(state: State, batch: Batch) -> Landed:
    state.batches.remove(batch)
    comment_ids, heads = {}, {}
    for number in batch.prs:
        entry = state.entries.pop(number, None)
        comment_ids[number] = entry.comment_id if entry else None
        heads[number] = entry.head if entry else ""
    return Landed(batch, comment_ids, heads)


def _bisect(state: State, batch: Batch, report: CheckReport) -> list[Effect]:
    detail = describe_failure(report)
    effects = drop_from(state, 0, f"batch {batch.id} {detail or 'failed'}")
    if len(batch.prs) == 1:
        effects += _dequeue(state, batch.prs[0], Reason.FAILED_ALONE, detail)
        return effects
    half = math.ceil(len(batch.prs) / 2)
    for number in batch.prs:
        entry = state.entries.get(number)
        if entry is not None:
            entry.batch_limit = half if entry.batch_limit is None else min(entry.batch_limit, half)
    return effects


# 3. formation ---------------------------------------------------------------


def ready_entries(state: State, observation: Observation, ordering: OrderingPolicy) -> list[Entry]:
    queued = [entry for entry in state.entries.values() if state.batch_of(entry.pr) is None]
    return [
        entry
        for entry in ordering.order(queued)
        if observation.prs[entry.pr].checks.verdict is Verdict.SUCCESS
    ]


def preempt(
    state: State, observation: Observation, config: Config, ordering: OrderingPolicy
) -> list[Effect]:
    """Make room for a hotfix by dropping every batch that does not carry one.

    Off by default: dropping a batch throws away the CI it has already run,
    and the hotfix is first in line for the next batch either way.
    """
    if not config.hotfix_preempts or not state.batches:
        return []
    if not any(entry.priority > 0 for entry in ready_entries(state, observation, ordering)):
        return []
    for index, batch in enumerate(state.batches):
        if not any(state.entries[number].priority > 0 for number in batch.prs):
            return drop_from(state, index, "a hotfix is waiting")
    return []


def next_batch(
    state: State,
    observation: Observation,
    config: Config,
    capacity: int,
    ordering: OrderingPolicy,
    formation: FormationPolicy,
) -> tuple[str, list[int]] | None:
    """The base and pull requests of the next batch to build, or None."""
    if len(state.batches) >= capacity:
        return None
    chosen = formation.form(ready_entries(state, observation, ordering), config.max_batch_size)
    if not chosen:
        return None
    base = state.batches[-1].head if state.batches else observation.main
    return base, [entry.pr for entry in chosen]


def allocate(state: State, config: Config) -> tuple[int, str]:
    batch_id = state.next_batch
    state.next_batch += 1
    return batch_id, f"{config.batch_branch_prefix}{batch_id}"


def record_build(
    state: State,
    batch_id: int,
    branch: str,
    base: str,
    result: BuildResult,
    now: str,
) -> list[Effect]:
    effects: list[Effect] = []
    for number, (reason, detail) in sorted(result.skipped.items()):
        if number in state.entries:
            effects += _dequeue(state, number, reason, detail)
    included = [number for number in result.commits if number in state.entries]
    if included:
        state.batches.append(
            Batch(
                id=batch_id,
                branch=branch,
                base=base,
                head=result.head,
                prs=included,
                commits={number: result.commits[number] for number in included},
                created_at=now,
            )
        )
    return effects


# 4. views -------------------------------------------------------------------


@dataclass(frozen=True)
class View:
    """What one queued pull request's status says."""

    position: int
    total: int
    summary: str
    batch: Batch | None
    waiting: CheckReport | None


def serving_order(state: State, ordering: OrderingPolicy) -> list[int]:
    batched = [number for batch in state.batches for number in batch.prs]
    queued = [entry for entry in state.entries.values() if state.batch_of(entry.pr) is None]
    return batched + [entry.pr for entry in ordering.order(queued)]


def views(state: State, observation: Observation, ordering: OrderingPolicy) -> dict[int, View]:
    order = serving_order(state, ordering)
    return {number: _view(state, observation, order, number) for number in order}


def view(
    state: State, observation: Observation, ordering: OrderingPolicy, number: int
) -> View | None:
    """One pull request's view, or None if it is not queued. `observation`
    needs only that pull request and its batch's report."""
    order = serving_order(state, ordering)
    return _view(state, observation, order, number) if number in order else None


def _view(state: State, observation: Observation, order: list[int], number: int) -> View:
    position = order.index(number) + 1
    batch = state.batch_of(number)
    pr = observation.prs[number]
    if batch is not None:
        report = observation.reports.get(batch.id)
        state_text = report.describe() if report else "starting checks"
        summary = f"Testing in batch {batch.id} ({state_text})"
        return View(position, len(order), summary, batch, None)
    if pr.checks.verdict is Verdict.SUCCESS:
        summary = f"Queued, position {position} of {len(order)}"
        return View(position, len(order), summary, None, None)
    summary = (
        f"Queued, position {position} of {len(order)}; "
        f"this PR's own checks are {pr.checks.describe()}"
    )
    return View(position, len(order), summary, None, pr.checks)


def queued_numbers(state: State) -> Iterable[int]:
    return sorted(state.entries)
