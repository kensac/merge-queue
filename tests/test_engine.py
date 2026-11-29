"""The merge queue's state machine and policies, without GitHub or git."""

from __future__ import annotations

import pytest
from tools.merge_queue import engine
from tools.merge_queue.config import Config
from tools.merge_queue.engine import (
    BatchDropped,
    BuildResult,
    Dequeued,
    Enqueued,
    Landed,
    Observation,
)
from tools.merge_queue.model import (
    CheckReport,
    Entry,
    PullRequest,
    Reason,
    State,
    Verdict,
)
from tools.merge_queue.policy import get_formation, get_ordering
from tools.merge_queue.store import Conflict, MemoryStore

CONFIG = Config(reject_patterns=("(?im)^co-authored-by:",))
GREEN = CheckReport(Verdict.SUCCESS)
PENDING = CheckReport(Verdict.PENDING, pending=("check",))
RED = CheckReport(Verdict.FAILURE, failing=("check",), urls={"check": "https://ci/1"})
ORDER = get_ordering("priority-fifo")
GREEDY = get_formation("greedy")


def pr(number, head=None, *, labels=("ready-to-merge",), checks=GREEN, **overrides):
    values = {
        "number": number,
        "head": head or f"h{number}",
        "state": "OPEN",
        "draft": False,
        "base": "main",
        "labels": frozenset(labels),
        "title": f"Change {number}",
        "body": "",
        "author": "someone",
        "head_ref": f"branch-{number}",
        "head_repo": "o/r",
        "checks": checks,
    }
    values.update(overrides)
    return PullRequest(**values)


def observe(*prs, main="m0", reports=None, landed=()):
    return Observation({p.number: p for p in prs}, main, reports or {}, set(landed))


def enqueue(state, *numbers, at=None):
    for index, number in enumerate(numbers):
        state.entries[number] = Entry(number, f"h{number}", at or f"2026-01-01T00:00:{index:02d}")


def build_batch(state, obs, capacity=1, formation=GREEDY):
    """Form one batch the way the runner does, with every candidate applying."""
    spec = engine.next_batch(state, obs, CONFIG, capacity, ORDER, formation)
    if spec is None:
        return None
    base, numbers = spec
    batch_id, branch = engine.allocate(state, CONFIG)
    head = f"b{batch_id}"
    result = BuildResult(head, {n: f"c{n}" for n in numbers})
    engine.record_build(state, batch_id, branch, base, result, "now")
    return state.batches[-1]


# sync ---------------------------------------------------------------------


def test_a_labelled_pull_request_is_enqueued_at_its_head():
    state = State()
    effects = engine.sync(state, observe(pr(1)), CONFIG, "t0")
    assert effects == [Enqueued(1)]
    assert state.entries[1].head == "h1"
    assert state.entries[1].enqueued_at == "t0"


def test_an_unlabelled_pull_request_is_not_enqueued():
    state = State()
    assert engine.sync(state, observe(pr(1, labels=())), CONFIG, "t0") == []
    assert state.entries == {}


def test_the_hotfix_label_alone_enqueues_with_priority():
    state = State()
    engine.sync(state, observe(pr(1, labels=("ready-to-merge:hotfix",))), CONFIG, "t0")
    assert state.entries[1].priority == 1


@pytest.mark.parametrize(
    ("observed", "reason"),
    [
        (pr(1, draft=True), Reason.DRAFT),
        (pr(1, base="release"), Reason.WRONG_BASE),
        (pr(1, checks=RED), Reason.CHECKS_FAILED),
        (pr(1, body="x\nCo-Authored-By: a <b@c>"), Reason.ADMISSION),
    ],
)
def test_an_ineligible_pull_request_is_refused_and_unlabelled(observed, reason):
    state = State()
    effects = engine.sync(state, observe(observed), CONFIG, "t0")
    assert state.entries == {}
    assert len(effects) == 1
    assert isinstance(effects[0], Dequeued)
    assert effects[0].reason is reason
    assert effects[0].remove_labels


def test_pending_own_checks_enqueue_but_are_not_ready():
    state = State()
    obs = observe(pr(1, checks=PENDING))
    engine.sync(state, obs, CONFIG, "t0")
    assert 1 in state.entries
    assert engine.next_batch(state, obs, CONFIG, 1, ORDER, GREEDY) is None


@pytest.mark.parametrize(
    ("observed", "reason", "removes_label"),
    [
        (None, Reason.CLOSED, False),
        (pr(1, state="MERGED"), Reason.CLOSED, False),
        (pr(1, labels=()), Reason.UNLABELLED, False),
        (pr(1, head="new"), Reason.NEW_PUSH, True),
        (pr(1, checks=RED), Reason.CHECKS_FAILED, True),
    ],
)
def test_an_entry_leaves_when_its_pull_request_changes(observed, reason, removes_label):
    state = State()
    enqueue(state, 1)
    obs = observe(*([observed] if observed else []))
    effects = engine.sync(state, obs, CONFIG, "t1")
    assert state.entries == {}
    (effect,) = effects
    assert isinstance(effect, Dequeued)
    assert effect.reason is reason
    assert effect.remove_labels is removes_label


def test_a_departing_entry_drops_its_batch_and_every_batch_built_on_it():
    state = State()
    enqueue(state, 1, 2, 3)
    obs = observe(pr(1), pr(2), pr(3))
    state.entries[1].batch_limit = 1  # force one PR per batch to make a chain
    state.entries[2].batch_limit = 1
    first = build_batch(state, obs, capacity=3)
    second = build_batch(state, obs, capacity=3)
    assert first is not None and second is not None
    assert second.base == first.head
    effects = engine.sync(state, observe(pr(1, head="moved"), pr(2), pr(3)), CONFIG, "t1")
    dropped = [effect.batch.id for effect in effects if isinstance(effect, BatchDropped)]
    assert dropped == [first.id, second.id]
    assert state.batches == []
    assert set(state.entries) == {2, 3}


# advance ------------------------------------------------------------------


def test_a_green_first_batch_lands_and_its_entries_leave():
    state = State()
    enqueue(state, 1, 2)
    obs = observe(pr(1), pr(2))
    batch = build_batch(state, obs)
    assert batch is not None and batch.prs == [1, 2] and batch.base == "m0"
    landed = []
    effects = engine.advance(
        state, observe(pr(1), pr(2), reports={batch.id: GREEN}), lambda b: landed.append(b) or True
    )
    assert landed == [batch]
    (effect,) = effects
    assert isinstance(effect, Landed)
    assert effect.batch.commits == {1: "c1", 2: "c2"}
    assert state.entries == {} and state.batches == []


def test_a_batch_formed_after_a_landing_builds_on_what_landed():
    state = State()
    enqueue(state, 1, 2)
    state.entries[1].batch_limit = 1
    obs = observe(pr(1), pr(2))
    first = build_batch(state, obs)
    assert first is not None and first.prs == [1]
    obs.reports[first.id] = GREEN
    engine.advance(state, obs, lambda b: True)
    second = build_batch(state, obs)
    assert second is not None and second.prs == [2]
    assert second.base == first.head


def test_a_refused_landing_keeps_the_batch():
    state = State()
    enqueue(state, 1)
    batch = build_batch(state, observe(pr(1)))
    assert batch is not None
    effects = engine.advance(state, observe(pr(1), reports={batch.id: GREEN}), lambda b: False)
    assert effects == []
    assert state.batches == [batch]


def test_a_pending_batch_waits():
    state = State()
    enqueue(state, 1)
    batch = build_batch(state, observe(pr(1)))
    assert batch is not None
    effects = engine.advance(state, observe(pr(1), reports={batch.id: PENDING}), lambda b: True)
    assert effects == []
    assert state.batches == [batch]


def test_a_speculative_batch_lands_right_after_the_one_before_it():
    state = State()
    enqueue(state, 1, 2)
    state.entries[1].batch_limit = 1
    obs = observe(pr(1), pr(2))
    first = build_batch(state, obs, capacity=2)
    second = build_batch(state, obs, capacity=2)
    assert first is not None and second is not None
    effects = engine.advance(
        state, observe(pr(1), pr(2), reports={first.id: GREEN, second.id: GREEN}), lambda b: True
    )
    assert [effect.batch.id for effect in effects if isinstance(effect, Landed)] == [1, 2]


def test_a_failed_speculative_batch_waits_for_the_batch_before_it():
    state = State()
    enqueue(state, 1, 2)
    state.entries[1].batch_limit = 1
    obs = observe(pr(1), pr(2))
    first = build_batch(state, obs, capacity=2)
    second = build_batch(state, obs, capacity=2)
    assert first is not None and second is not None
    effects = engine.advance(
        state, observe(pr(1), pr(2), reports={first.id: PENDING, second.id: RED}), lambda b: True
    )
    assert effects == []
    assert len(state.batches) == 2


def test_main_moving_outside_the_queue_drops_the_chain():
    state = State()
    enqueue(state, 1)
    batch = build_batch(state, observe(pr(1)))
    assert batch is not None
    effects = engine.advance(
        state, observe(pr(1), main="elsewhere", reports={batch.id: GREEN}), lambda b: True
    )
    assert [type(effect) for effect in effects] == [BatchDropped]
    assert state.batches == [] and 1 in state.entries


def test_a_batch_main_already_contains_is_finished_without_landing_again():
    """Recovery: a run moved main, then died before saving its state."""
    state = State()
    enqueue(state, 1)
    batch = build_batch(state, observe(pr(1)))
    assert batch is not None

    def land(b):
        raise AssertionError("must not land twice")

    effects = engine.advance(state, observe(pr(1), main=batch.head, landed={batch.id}), land)
    assert [type(effect) for effect in effects] == [Landed]
    assert state.entries == {}


# bisection ----------------------------------------------------------------


def test_a_failed_batch_is_retested_in_halves():
    state = State()
    enqueue(state, 1, 2, 3, 4, 5)
    obs = observe(*(pr(n) for n in range(1, 6)))
    batch = build_batch(state, obs)
    assert batch is not None and batch.prs == [1, 2, 3, 4, 5]
    engine.advance(state, observe(*obs.prs.values(), reports={batch.id: RED}), lambda b: True)
    assert state.batches == []
    assert {n: state.entries[n].batch_limit for n in range(1, 6)} == dict.fromkeys(range(1, 6), 3)
    retry = build_batch(state, obs)
    assert retry is not None and retry.prs == [1, 2, 3]


def test_bisection_narrows_to_the_pull_request_that_fails_alone():
    """#3 breaks the build. Each round halves the batch it is in until it fails alone."""
    state = State()
    numbers = list(range(1, 9))
    enqueue(state, *numbers)
    removed = []
    for _ in range(20):
        obs = observe(*(pr(n) for n in state.entries))
        batch = build_batch(state, obs)
        if batch is None:
            break
        report = RED if 3 in batch.prs else GREEN
        effects = engine.advance(
            state, observe(*obs.prs.values(), reports={batch.id: report}), lambda b: True
        )
        removed += [effect for effect in effects if isinstance(effect, Dequeued)]
    assert state.entries == {}
    assert [(effect.pr, effect.reason) for effect in removed] == [(3, Reason.FAILED_ALONE)]
    assert "https://ci/1" in removed[0].detail


def test_a_failed_batch_of_one_removes_that_pull_request():
    state = State()
    enqueue(state, 1)
    batch = build_batch(state, observe(pr(1)))
    assert batch is not None
    effects = engine.advance(state, observe(pr(1), reports={batch.id: RED}), lambda b: True)
    dropped, removed = effects
    assert isinstance(dropped, BatchDropped)
    assert isinstance(removed, Dequeued)
    assert removed.reason is Reason.FAILED_ALONE


# formation ----------------------------------------------------------------


def test_capacity_bounds_the_batches_in_flight():
    state = State()
    enqueue(state, 1, 2)
    obs = observe(pr(1), pr(2))
    state.entries[1].batch_limit = 1
    assert build_batch(state, obs, capacity=1) is not None
    assert build_batch(state, obs, capacity=1) is None


def test_skipped_candidates_leave_and_the_rest_form_the_batch():
    state = State()
    enqueue(state, 1, 2, 3)
    obs = observe(pr(1), pr(2), pr(3))
    spec = engine.next_batch(state, obs, CONFIG, 1, ORDER, GREEDY)
    assert spec is not None
    base = spec[0]
    batch_id, branch = engine.allocate(state, CONFIG)
    result = BuildResult("b", {1: "c1", 3: "c3"}, {2: (Reason.CONFLICT, "a.py")})
    effects = engine.record_build(state, batch_id, branch, base, result, "now")
    assert [(e.pr, e.reason) for e in effects if isinstance(e, Dequeued)] == [(2, Reason.CONFLICT)]
    assert state.batches[0].prs == [1, 3]
    assert state.batches[0].branch == "merge-queue/batch-1"


def test_a_build_that_includes_nothing_records_no_batch():
    state = State()
    enqueue(state, 1)
    batch_id, branch = engine.allocate(state, CONFIG)
    result = BuildResult("m0", {}, {1: (Reason.NO_CHANGES, "")})
    engine.record_build(state, batch_id, branch, "m0", result, "now")
    assert state.batches == [] and state.entries == {}


def test_the_hotfix_goes_first_in_the_next_batch():
    state = State()
    enqueue(state, 1, 2)
    state.entries[2].priority = 1
    state.entries[1].batch_limit = 1
    state.entries[2].batch_limit = 1
    batch = build_batch(state, observe(pr(1), pr(2)))
    assert batch is not None and batch.prs == [2]


def test_preemption_drops_batches_without_the_hotfix_only_when_configured():
    state = State()
    enqueue(state, 1)
    obs = observe(pr(1), pr(2))
    assert build_batch(state, obs) is not None
    state.entries[2] = Entry(2, "h2", "later", priority=1)
    assert engine.preempt(state, obs, CONFIG, ORDER) == []
    preempting = Config(hotfix_preempts=True)
    effects = engine.preempt(state, obs, preempting, ORDER)
    assert [type(effect) for effect in effects] == [BatchDropped]
    batch = build_batch(state, obs)
    assert batch is not None and batch.prs == [2, 1]


def test_greedy_stops_at_the_tightest_limit_without_reordering():
    entries = [Entry(1, "a", "1"), Entry(2, "b", "2", batch_limit=2), Entry(3, "c", "3")]
    assert [e.pr for e in GREEDY.form(entries, None)] == [1, 2]
    assert [e.pr for e in GREEDY.form(entries, 1)] == [1]
    assert [e.pr for e in get_formation("single").form(entries, None)] == [1]


def test_priority_fifo_orders_by_priority_then_arrival():
    entries = [Entry(1, "a", "3"), Entry(2, "b", "1"), Entry(3, "c", "2", priority=1)]
    assert [e.pr for e in ORDER.order(entries)] == [3, 2, 1]
    assert [e.pr for e in get_ordering("fifo").order(entries)] == [2, 3, 1]


def test_an_unknown_policy_names_the_known_ones():
    with pytest.raises(KeyError, match="greedy"):
        get_formation("nope")


# views and persistence ----------------------------------------------------


def test_views_number_batched_entries_first_then_the_queue():
    state = State()
    enqueue(state, 1, 2, 3)
    state.entries[1].batch_limit = 1
    obs = observe(pr(1), pr(2), pr(3, checks=PENDING))
    batch = build_batch(state, obs)
    assert batch is not None
    views = engine.views(state, obs, ORDER)
    assert {n: views[n].position for n in views} == {1: 1, 2: 2, 3: 3}
    assert views[1].batch is batch
    assert views[3].waiting is PENDING
    assert "waiting on: check" in views[3].summary


def test_state_round_trips_through_json():
    state = State()
    enqueue(state, 1, 2)
    state.entries[1].batch_limit = 1
    build_batch(state, observe(pr(1), pr(2)))
    assert State.from_json(state.to_json()) == state


def test_state_written_by_an_older_version_still_loads():
    state = State()
    enqueue(state, 1)
    build_batch(state, observe(pr(1)))
    data = state.to_json()
    data["batches"][0]["dispatched"] = {"ci.yml": 1}
    data["entries"]["1"]["retired_field"] = True
    assert State.from_json(data) == state


def test_the_store_refuses_a_write_based_on_a_stale_read():
    store = MemoryStore()
    state, version = store.load()
    store.save(state, version, "first")
    with pytest.raises(Conflict):
        store.save(state, version, "second")
