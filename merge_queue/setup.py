"""Whether the repository calling the queue is wired up the way the queue needs.

The configuration names workflows and labels that live in the calling
repository, where nothing else checks them: a workflow renamed in
`[checks] workflows` leaves every batch waiting on checks that never run, and
a label the calling workflow does not filter on is never seen. The action
runs this before every reconcile, so a mismatch fails the run that would
otherwise have waited on it silently.
"""

from __future__ import annotations

import os
import re
from pathlib import Path

from merge_queue.config import Config

WORKFLOWS = Path(".github/workflows")


def calling_workflow(root: Path) -> Path | None:
    """The workflow file running the queue on Actions, from GITHUB_WORKFLOW_REF
    (`owner/repo/.github/workflows/<file>@<ref>`), or None off Actions."""
    ref = os.environ.get("GITHUB_WORKFLOW_REF", "")
    match = re.search(r"/(\.github/workflows/[^@]+)@", ref)
    return root / match.group(1) if match else None


# `workflow_dispatch` as a trigger in any of the forms `on:` takes: a mapping
# key, a block or flow list item, or the bare value.
_DISPATCHABLE = re.compile(
    r"""^\s*["']?on["']?\s*:\s*(?:workflow_dispatch\s*$|\[[^\]]*\bworkflow_dispatch\b)"""
    r"""|^\s+(?:-\s*)?workflow_dispatch\s*(?::|$)""",
    re.M,
)


def dispatchable(text: str) -> bool:
    return bool(_DISPATCHABLE.search(text))


# `issue_comment` as a trigger, in the same forms.
_COMMENTS = re.compile(
    r"""^\s*["']?on["']?\s*:\s*(?:issue_comment\s*$|\[[^\]]*\bissue_comment\b)"""
    r"""|^\s+(?:-\s*)?issue_comment\s*(?::|$)""",
    re.M,
)
# A step running the action in command mode.
_COMMAND_MODE = re.compile(r"""^\s+mode\s*:\s*["']?command["']?\s*(?:#.*)?$""", re.M)


def handles_commands(text: str) -> bool:
    """Whether a workflow that receives comments applies them in command mode."""
    return not _COMMENTS.search(text) or bool(_COMMAND_MODE.search(text))


def problems(root: Path, config: Config, workflow: Path | None) -> list[str]:
    """What is wrong with the calling repository's setup; empty when nothing is."""
    found: list[str] = []
    for name in config.check_workflows + config.after_land_workflows:
        if not (root / WORKFLOWS / name).exists():
            found.append(f"{WORKFLOWS / name} is named in the configuration and does not exist")
    for name in config.after_land_workflows:
        path = root / WORKFLOWS / name
        if path.exists() and not dispatchable(path.read_text()):
            found.append(
                f"{WORKFLOWS / name} is dispatched after landing and has no workflow_dispatch"
            )
    if workflow is not None and workflow.exists():
        text = workflow.read_text()
        # A run watching a batch hands over to a fresh run by dispatching it.
        if not dispatchable(text):
            found.append(f"{workflow.relative_to(root)} has no workflow_dispatch to hand over to")
        # The calling workflow filters events before a runner is spent, by
        # these names, quoted as YAML strings.
        # Comment commands are applied in command mode, outside the
        # concurrency group, or a superseded run loses them.
        if not handles_commands(text):
            found.append(
                f"{workflow.relative_to(root)} triggers on issue_comment and runs no step "
                "with `mode: command` to apply comment commands"
            )
        for name in (*config.labels, config.batch_branch_prefix):
            if f"'{name}'" not in text:
                found.append(f"{workflow.relative_to(root)} does not filter events by '{name}'")
    return found
