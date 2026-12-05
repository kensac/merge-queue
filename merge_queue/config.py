"""The queue's configuration, read from the repository's `.github/merge-queue.toml`.

Every knob that bounds the queue's behaviour must either be measured at run
time or carry a stated reason in the file. A number with no reason beside it
is refused at load, so a limit cannot be picked and forgotten.
"""

from __future__ import annotations

import re
import tomllib
from dataclasses import dataclass, field
from pathlib import Path

DEFAULT_PATH = Path(".github/merge-queue.toml")


class ConfigError(ValueError):
    pass


@dataclass(frozen=True)
class Config:
    base: str = "main"
    label: str = "ready-to-merge"
    hotfix_label: str = "ready-to-merge:hotfix"
    batch_branch_prefix: str = "merge-queue/batch-"
    state_branch: str = "merge-queue/state"
    state_path: str = "state.json"
    ordering: str = "priority-fifo"
    formation: str = "greedy"
    hotfix_preempts: bool = False
    delete_head_branch: bool = True
    # Capacity. `runner_concurrency` is the plan's concurrent-job limit; the
    # number of batches tested at once is derived from it and the measured
    # jobs per CI run unless `concurrent_batches` overrides it with a reason.
    runner_concurrency: int = 20
    concurrent_batches: int | None = None
    max_batch_size: int | None = None
    # Checks.
    check_sources: tuple[str, ...] = ("protection", "branch", "rulesets")
    fallback_checks: tuple[str, ...] = ()
    # The workflows that produce the required checks. No default: they are
    # the repository's own, and a batch is judged by nothing else.
    check_workflows: tuple[str, ...] = ()
    after_land_workflows: tuple[str, ...] = ()
    # Admission.
    reject_patterns: tuple[str, ...] = field(default_factory=tuple)
    # Comment commands are honoured from these author associations only.
    command_associations: tuple[str, ...] = ("OWNER", "MEMBER", "COLLABORATOR")

    @property
    def labels(self) -> tuple[str, str]:
        return (self.label, self.hotfix_label)


# Settings that bound behaviour with a number: each needs `<name>_reason`.
_REASONED = ("runner_concurrency", "concurrent_batches", "max_batch_size")


def load(path: Path = DEFAULT_PATH) -> Config:
    return parse(tomllib.loads(path.read_text()))


def parse(data: dict) -> Config:
    queue = data.get("queue", {})
    capacity = data.get("capacity", {})
    checks = data.get("checks", {})
    admission = data.get("admission", {})
    known = {
        "queue": {
            "base",
            "label",
            "hotfix_label",
            "batch_branch_prefix",
            "state_branch",
            "state_path",
            "ordering",
            "formation",
            "hotfix_preempts",
            "delete_head_branch",
            "command_associations",
        },
        "capacity": {name for name in _REASONED} | {f"{name}_reason" for name in _REASONED},
        "checks": {"sources", "fallback", "workflows", "after_land_dispatch"},
        "admission": {"reject_patterns"},
    }
    for section, keys in known.items():
        unknown = set(data.get(section, {})) - keys
        if unknown:
            raise ConfigError(f"Unknown keys in [{section}]: {sorted(unknown)}")
    unknown_sections = set(data) - set(known)
    if unknown_sections:
        raise ConfigError(f"Unknown sections: {sorted(unknown_sections)}")
    for name in _REASONED:
        if name in capacity:
            value = capacity[name]
            if not isinstance(value, int) or isinstance(value, bool) or value < 1:
                raise ConfigError(f"capacity.{name} must be a positive integer")
            reason = capacity.get(f"{name}_reason", "")
            if not isinstance(reason, str) or not reason.strip():
                raise ConfigError(f"capacity.{name} needs capacity.{name}_reason saying why")
    for pattern in admission.get("reject_patterns", ()):
        try:
            re.compile(pattern)
        except re.error as error:
            raise ConfigError(f"Bad admission pattern {pattern!r}: {error}") from error
    defaults = Config()
    config = Config(
        base=queue.get("base", defaults.base),
        label=queue.get("label", defaults.label),
        hotfix_label=queue.get("hotfix_label", defaults.hotfix_label),
        batch_branch_prefix=queue.get("batch_branch_prefix", defaults.batch_branch_prefix),
        state_branch=queue.get("state_branch", defaults.state_branch),
        state_path=queue.get("state_path", defaults.state_path),
        ordering=queue.get("ordering", defaults.ordering),
        formation=queue.get("formation", defaults.formation),
        hotfix_preempts=bool(queue.get("hotfix_preempts", defaults.hotfix_preempts)),
        delete_head_branch=bool(queue.get("delete_head_branch", defaults.delete_head_branch)),
        command_associations=tuple(
            queue.get("command_associations", defaults.command_associations)
        ),
        runner_concurrency=capacity.get("runner_concurrency", defaults.runner_concurrency),
        concurrent_batches=capacity.get("concurrent_batches"),
        max_batch_size=capacity.get("max_batch_size"),
        check_sources=tuple(checks.get("sources", defaults.check_sources)),
        fallback_checks=tuple(checks.get("fallback", ())),
        check_workflows=tuple(checks.get("workflows", defaults.check_workflows)),
        after_land_workflows=tuple(checks.get("after_land_dispatch", ())),
        reject_patterns=tuple(admission.get("reject_patterns", ())),
    )
    if config.label == config.hotfix_label:
        raise ConfigError("The queue and hotfix labels must differ")
    if not config.batch_branch_prefix or config.state_branch.startswith(config.batch_branch_prefix):
        raise ConfigError("The state branch must not look like a batch branch")
    if not config.check_workflows:
        raise ConfigError("checks.workflows must name the workflows that produce required checks")
    return config
