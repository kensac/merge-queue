"""Comment commands, translated into the labels that carry intent.

    /queue            enqueue (adds the queue label)
    /queue hotfix     enqueue at the front (adds the hotfix label)
    /queue dequeue    leave the queue (removes both labels); `remove` also works
    /queue status     refresh the status comment

Labels stay the single source of truth: a command only changes labels, outside
the queue's concurrency group, and the reconcile it dispatches then handles the
labels like any other.
"""

from __future__ import annotations

import enum
from dataclasses import dataclass

from merge_queue.config import Config


class Command(enum.Enum):
    ENQUEUE = "enqueue"
    HOTFIX = "hotfix"
    DEQUEUE = "dequeue"
    STATUS = "status"


_WORDS = {
    "": Command.ENQUEUE,
    "enqueue": Command.ENQUEUE,
    "hotfix": Command.HOTFIX,
    "priority": Command.HOTFIX,
    "dequeue": Command.DEQUEUE,
    "remove": Command.DEQUEUE,
    "cancel": Command.DEQUEUE,
    "status": Command.STATUS,
}


class UnknownCommand(ValueError):
    pass


def parse(body: str) -> Command | None:
    """The command on the comment's first line, or None if it is not one."""
    first = body.strip().splitlines()[0].strip() if body.strip() else ""
    words = first.split()
    if not words or words[0].lower() != "/queue":
        return None
    argument = words[1].lower() if len(words) > 1 else ""
    try:
        return _WORDS[argument]
    except KeyError:
        raise UnknownCommand(
            f"Unknown queue command `{argument}`. Use /queue, /queue hotfix, "
            "/queue dequeue or /queue status."
        ) from None


@dataclass(frozen=True)
class LabelChange:
    add: tuple[str, ...] = ()
    remove: tuple[str, ...] = ()


def label_change(command: Command, config: Config) -> LabelChange:
    if command is Command.ENQUEUE:
        return LabelChange(add=(config.label,))
    if command is Command.HOTFIX:
        return LabelChange(add=(config.hotfix_label,))
    if command is Command.DEQUEUE:
        return LabelChange(remove=config.labels)
    return LabelChange()


def authorised(association: str, config: Config) -> bool:
    return association.upper() in config.command_associations
