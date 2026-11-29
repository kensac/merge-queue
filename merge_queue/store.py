"""Where the queue keeps its state between runs.

One JSON file on a branch of its own, read and written through the contents
API. A write names the blob it replaces, so two runs that both read the same
state cannot both write: the second gets a conflict and changes nothing. The
workflow's concurrency group already keeps runs on Actions to one at a time;
the compare-and-swap covers a run started by hand alongside it.
"""

from __future__ import annotations

import base64
import json
from typing import Protocol

from tools.merge_queue.github import GitHub, GitHubError, quote
from tools.merge_queue.model import State


class Conflict(RuntimeError):
    pass


class Store(Protocol):
    def load(self) -> tuple[State, str | None]: ...

    def save(self, state: State, version: str | None, summary: str) -> str: ...


class MemoryStore:
    def __init__(self, state: State | None = None) -> None:
        self.data = state.to_json() if state else None
        self.version = 0 if state else None

    def load(self) -> tuple[State, str | None]:
        if self.data is None:
            return State(), None
        return State.from_json(json.loads(json.dumps(self.data))), str(self.version)

    def save(self, state: State, version: str | None, summary: str) -> str:
        current = None if self.version is None else str(self.version)
        if version != current:
            raise Conflict(f"state moved from {version} to {current}")
        self.data = state.to_json()
        self.version = (self.version or 0) + 1
        return str(self.version)


class BranchStore:
    def __init__(self, github: GitHub, branch: str, path: str) -> None:
        self.github = github
        self.branch = branch
        self.path = path

    def load(self) -> tuple[State, str | None]:
        try:
            payload = self.github.get(
                self.github.repo(f"/contents/{self.path}?ref={quote(self.branch)}")
            )
        except GitHubError as error:
            if error.status == 404:
                return State(), None
            raise
        assert isinstance(payload, dict)
        data = json.loads(base64.b64decode(payload["content"]))
        return State.from_json(data), payload["sha"]

    def save(self, state: State, version: str | None, summary: str) -> str:
        content = json.dumps(state.to_json(), indent=2, sort_keys=True) + "\n"
        if version is None:
            self._create_branch(content, summary)
            return self.load()[1] or ""
        try:
            payload = self.github.put(
                self.github.repo(f"/contents/{self.path}"),
                {
                    "message": summary,
                    "content": base64.b64encode(content.encode()).decode(),
                    "sha": version,
                    "branch": self.branch,
                },
            )
        except GitHubError as error:
            if error.status in (409, 422):
                raise Conflict(str(error)) from error
            raise
        assert isinstance(payload, dict)
        return payload["content"]["sha"]

    def _create_branch(self, content: str, summary: str) -> None:
        """Create the state branch as an orphan holding only the state file."""
        repo = self.github.repo
        tree = self.github.post(
            repo("/git/trees"),
            {"tree": [{"path": self.path, "mode": "100644", "type": "blob", "content": content}]},
        )
        assert isinstance(tree, dict)
        commit = self.github.post(
            repo("/git/commits"), {"message": summary, "tree": tree["sha"], "parents": []}
        )
        assert isinstance(commit, dict)
        try:
            self.github.post(
                repo("/git/refs"), {"ref": f"refs/heads/{self.branch}", "sha": commit["sha"]}
            )
        except GitHubError as error:
            if error.status == 422:
                raise Conflict("the state branch was created by another run") from error
            raise
