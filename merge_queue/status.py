"""The text of the status comment the queue keeps on each pull request."""

from __future__ import annotations

from tools.merge_queue.engine import Dequeued, Landed, View
from tools.merge_queue.model import Batch

MARKER = "<!-- merge-queue-status -->"


def _batch_line(batch: Batch, repository: str, runs: dict[int, str]) -> str:
    others = ", ".join(f"#{number}" for number in batch.prs)
    run = runs.get(batch.id)
    run_text = f" ([CI]({run}))" if run else ""
    return (
        f"Batch {batch.id} on [`{batch.branch}`](https://github.com/{repository}/tree/"
        f"{batch.branch}): {others}. Testing commit `{batch.head[:7]}`{run_text}."
    )


def queued(view: View, repository: str, runs: dict[int, str], label: str) -> str:
    lines = [MARKER, f"**Merge queue:** {view.summary}.", ""]
    if view.batch is not None:
        lines.append(_batch_line(view.batch, repository, runs))
        lines.append("")
        lines.append(
            "When the required checks pass on that commit, main fast-forwards to it and this "
            "PR is closed with a link to its commit."
        )
    elif view.waiting is not None:
        lines.append("It joins a batch once its own required checks pass on its head.")
    else:
        lines.append("It joins the next batch when the queue has a free batch slot.")
    lines += [
        "",
        f"Pushing to this branch removes it from the queue. `/queue dequeue` or removing "
        f"`{label}` takes it out.",
    ]
    return "\n".join(lines)


def removed(effect: Dequeued) -> str:
    detail = f" ({effect.detail})" if effect.detail else ""
    return "\n".join(
        [
            MARKER,
            f"**Merge queue:** removed from the queue: {effect.reason.value}{detail}.",
            "",
            "Fix it and label it again, or comment `/queue`, to requeue.",
        ]
    )


def landed(effect: Landed, number: int, repository: str) -> str:
    commit = effect.batch.commits.get(number, "")
    return "\n".join(
        [
            MARKER,
            f"**Merge queue:** landed on main as "
            f"https://github.com/{repository}/commit/{commit} in batch {effect.batch.id} "
            f"(with {', '.join(f'#{n}' for n in effect.batch.prs)}).",
            "",
            "Closing this pull request: its change is on main as its own commit.",
        ]
    )


def short(text: str) -> str:
    """A commit status description: GitHub keeps 140 characters."""
    return text if len(text) <= 140 else text[:137] + "..."
