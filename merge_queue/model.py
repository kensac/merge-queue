"""The queue's persisted state and what it observes from GitHub each run."""

from __future__ import annotations

import enum
from dataclasses import asdict, dataclass, field

STATE_VERSION = 1


@dataclass
class Entry:
    """One queued pull request.

    `head` is the commit the pull request pointed at when it was enqueued. A
    different head on a later run means someone pushed, and the entry leaves
    the queue: what was approved for merging is no longer what would merge.

    `batch_limit` is set by bisection. An entry that was in a failed batch of
    n may only be retested in a batch of at most ceil(n / 2), so a failure
    narrows to one pull request in log2(n) rounds.
    """

    pr: int
    head: str
    enqueued_at: str
    priority: int = 0
    batch_limit: int | None = None
    comment_id: int | None = None
    status_digest: str = ""


@dataclass
class Batch:
    """Pull requests being tested together on one branch.

    Batches form a chain: the first is built on main, each later one on the
    head of the one before it (a speculative batch). Landing the first moves
    main to its head, which is exactly the base of the second.
    """

    id: int
    branch: str
    base: str
    head: str
    prs: list[int]
    commits: dict[int, str]
    created_at: str
    # Per workflow, how many runs on this head the queue expects to exist: the
    # count it saw when it last dispatched, plus one. Fewer means the run it
    # dispatched has not appeared yet, so it must not dispatch again.
    dispatched: dict[str, int] = field(default_factory=dict)


@dataclass
class State:
    version: int = STATE_VERSION
    next_batch: int = 1
    entries: dict[int, Entry] = field(default_factory=dict)
    batches: list[Batch] = field(default_factory=list)

    def batch_of(self, pr: int) -> Batch | None:
        return next((batch for batch in self.batches if pr in batch.prs), None)

    def to_json(self) -> dict:
        return {
            "version": self.version,
            "next_batch": self.next_batch,
            "entries": {str(pr): asdict(entry) for pr, entry in sorted(self.entries.items())},
            "batches": [
                {**asdict(batch), "commits": {str(k): v for k, v in batch.commits.items()}}
                for batch in self.batches
            ],
        }

    @classmethod
    def from_json(cls, data: dict) -> State:
        if data.get("version") != STATE_VERSION:
            raise ValueError(f"Unsupported merge queue state version: {data.get('version')!r}")
        return cls(
            version=STATE_VERSION,
            next_batch=int(data["next_batch"]),
            entries={int(pr): Entry(**entry) for pr, entry in data["entries"].items()},
            batches=[
                Batch(
                    **{
                        **batch,
                        "prs": [int(pr) for pr in batch["prs"]],
                        "commits": {int(k): v for k, v in batch["commits"].items()},
                    }
                )
                for batch in data["batches"]
            ],
        )


class Verdict(enum.Enum):
    SUCCESS = "success"
    PENDING = "pending"
    FAILURE = "failure"


@dataclass(frozen=True)
class CheckReport:
    """The required checks on one commit, reduced to a verdict.

    `failing` and `pending` name the required checks in each state, and
    `urls` links each check to its run, for the status comment.
    """

    verdict: Verdict
    failing: tuple[str, ...] = ()
    pending: tuple[str, ...] = ()
    urls: dict[str, str] = field(default_factory=dict)

    def describe(self) -> str:
        if self.verdict is Verdict.SUCCESS:
            return "all required checks passed"
        if self.verdict is Verdict.FAILURE:
            return "failed: " + ", ".join(self.failing)
        return "waiting on: " + ", ".join(self.pending)


@dataclass(frozen=True)
class PullRequest:
    """A pull request as observed this run."""

    number: int
    head: str
    state: str  # OPEN, CLOSED or MERGED
    draft: bool
    base: str
    labels: frozenset[str]
    title: str
    body: str
    author: str
    head_ref: str
    head_repo: str | None
    checks: CheckReport
    url: str = ""
    node_id: str = ""
    auto_merge: bool = False


class Reason(enum.Enum):
    """Why a pull request left the queue. The value is the sentence shown."""

    UNLABELLED = "the queue label was removed"
    CLOSED = "the pull request was closed"
    NEW_PUSH = "new commits were pushed after it was queued; label it again to requeue"
    CHECKS_FAILED = "a required check failed on the pull request's own head"
    DRAFT = "it is a draft"
    WRONG_BASE = "it does not target the queue's base branch"
    ADMISSION = "its title or body failed an admission rule"
    CONFLICT = "it does not apply cleanly; rebase it onto main and label it again"
    WORKFLOW_CHANGE = (
        "it changes .github/workflows, which the workflow token cannot push; "
        "merge it directly, or set the MERGE_QUEUE_TOKEN secret"
    )
    NO_CHANGES = "it has no changes left against main"
    FAILED_ALONE = "its batch failed and it failed again when tested on its own"
