"""Pluggable policies: the order entries are served in, and how batches form.

A policy is registered under a name and chosen in `.github/merge-queue.toml`.
To add one, write a class with the same method and decorate it with
`@ordering("name")` or `@formation("name")`.
"""

from __future__ import annotations

from collections.abc import Callable, Sequence
from typing import Protocol

from tools.merge_queue.model import Entry


class OrderingPolicy(Protocol):
    def order(self, entries: Sequence[Entry]) -> list[Entry]:
        """Return the entries in the order they should be served."""
        ...


class FormationPolicy(Protocol):
    def form(self, ready: Sequence[Entry], max_size: int | None) -> list[Entry]:
        """Choose the next batch from the ready entries, already in serving order.

        Must return a prefix of `ready` (the queue never lets a later entry
        overtake an earlier one inside formation; ordering is the ordering
        policy's job), and must honour each chosen entry's `batch_limit`.
        """
        ...


_ORDERINGS: dict[str, Callable[[], OrderingPolicy]] = {}
_FORMATIONS: dict[str, Callable[[], FormationPolicy]] = {}


def ordering(name: str):
    def register(cls):
        _ORDERINGS[name] = cls
        return cls

    return register


def formation(name: str):
    def register(cls):
        _FORMATIONS[name] = cls
        return cls

    return register


def get_ordering(name: str) -> OrderingPolicy:
    try:
        return _ORDERINGS[name]()
    except KeyError:
        raise KeyError(f"Unknown ordering policy {name!r}; known: {sorted(_ORDERINGS)}") from None


def get_formation(name: str) -> FormationPolicy:
    try:
        return _FORMATIONS[name]()
    except KeyError:
        raise KeyError(f"Unknown formation policy {name!r}; known: {sorted(_FORMATIONS)}") from None


@ordering("priority-fifo")
class PriorityFifo:
    """Higher priority first (the hotfix label), then first enqueued first."""

    def order(self, entries: Sequence[Entry]) -> list[Entry]:
        return sorted(entries, key=lambda entry: (-entry.priority, entry.enqueued_at, entry.pr))


@ordering("fifo")
class Fifo:
    """First enqueued first, ignoring priority."""

    def order(self, entries: Sequence[Entry]) -> list[Entry]:
        return sorted(entries, key=lambda entry: (entry.enqueued_at, entry.pr))


@formation("greedy")
class Greedy:
    """Take every ready entry, in order, while every limit still holds.

    No size cap of its own: bisection bounds what a failure costs (log2 of the
    batch in extra rounds), and a smaller batch only makes the queue wait for
    CI more times. A cap comes from `capacity.max_batch_size`, with a reason.
    """

    def form(self, ready: Sequence[Entry], max_size: int | None) -> list[Entry]:
        chosen: list[Entry] = []
        limit = max_size
        for entry in ready:
            candidate_limit = _tighter(limit, entry.batch_limit)
            if candidate_limit is not None and len(chosen) + 1 > candidate_limit:
                break
            chosen.append(entry)
            limit = candidate_limit
        return chosen


@formation("single")
class Single:
    """One pull request per batch: the serial queue, for comparison or caution."""

    def form(self, ready: Sequence[Entry], max_size: int | None) -> list[Entry]:
        return list(ready[:1])


def _tighter(a: int | None, b: int | None) -> int | None:
    if a is None:
        return b
    if b is None:
        return a
    return min(a, b)
