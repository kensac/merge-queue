"""A small GitHub REST and GraphQL client over the standard library."""

from __future__ import annotations

import json
import logging
import re
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Iterator

log = logging.getLogger(__name__)

API = "https://api.github.com"


class GitHubError(RuntimeError):
    def __init__(self, status: int, method: str, path: str, body: str) -> None:
        super().__init__(f"{method} {path} -> {status}: {body[:500]}")
        self.status = status
        self.body = body


class GitHub:
    """REST and GraphQL calls for one repository.

    Transient failures (5xx, and the secondary rate limit's 403/429 with a
    retry hint) are retried with backoff. Three attempts: a transient GitHub
    error clears within seconds, and the scheduled run is the retry beyond
    that, so a longer loop would only hold the queue's single runner.
    """

    attempts = 3

    def __init__(self, token: str, repository: str, api: str = API) -> None:
        self.token = token
        self.repository = repository
        self.api = api
        self.calls = 0

    def request(self, method: str, path: str, body: dict | None = None) -> tuple[object, dict]:
        url = path if path.startswith("http") else f"{self.api}{path}"
        data = json.dumps(body).encode() if body is not None else None
        for attempt in range(1, self.attempts + 1):
            request = urllib.request.Request(url, data=data, method=method)  # noqa: S310
            request.add_header("Authorization", f"Bearer {self.token}")
            request.add_header("Accept", "application/vnd.github+json")
            request.add_header("X-GitHub-Api-Version", "2022-11-28")
            request.add_header("User-Agent", "merge-queue")
            if data is not None:
                request.add_header("Content-Type", "application/json")
            self.calls += 1
            try:
                with urllib.request.urlopen(request, timeout=60) as response:  # noqa: S310
                    raw = response.read()
                    headers = dict(response.headers)
                    return (json.loads(raw) if raw else None), headers
            except urllib.error.HTTPError as error:
                text = error.read().decode(errors="replace")
                retryable = error.code >= 500 or (
                    error.code in (403, 429)
                    and ("secondary rate limit" in text.lower() or error.headers.get("Retry-After"))
                )
                if retryable and attempt < self.attempts:
                    wait = int(error.headers.get("Retry-After") or 2**attempt)
                    log.warning("%s %s -> %s; retrying in %ss", method, path, error.code, wait)
                    time.sleep(wait)
                    continue
                raise GitHubError(error.code, method, path, text) from None
        raise AssertionError("unreachable")

    def get(self, path: str) -> object:
        return self.request("GET", path)[0]

    def post(self, path: str, body: dict) -> object:
        return self.request("POST", path, body)[0]

    def patch(self, path: str, body: dict) -> object:
        return self.request("PATCH", path, body)[0]

    def put(self, path: str, body: dict) -> object:
        return self.request("PUT", path, body)[0]

    def delete(self, path: str) -> None:
        self.request("DELETE", path)

    def paginate(self, path: str, key: str | None = None) -> Iterator[dict]:
        """Every item of a paginated list, following the Link header."""
        separator = "&" if "?" in path else "?"
        url: str | None = f"{path}{separator}per_page=100"
        while url:
            payload, headers = self.request("GET", url)
            items = payload[key] if key and isinstance(payload, dict) else payload
            yield from items  # type: ignore[misc]
            url = _next_link(headers.get("Link") or headers.get("link") or "")

    def graphql(self, query: str, variables: dict) -> dict:
        payload, _ = self.request("POST", "/graphql", {"query": query, "variables": variables})
        assert isinstance(payload, dict)
        if payload.get("errors"):
            raise GitHubError(200, "POST", "/graphql", json.dumps(payload["errors"]))
        return payload["data"]

    def repo(self, suffix: str = "") -> str:
        return f"/repos/{self.repository}{suffix}"


def _next_link(header: str) -> str | None:
    for part in header.split(","):
        match = re.search(r'<([^>]+)>;\s*rel="next"', part)
        if match:
            return match.group(1)
    return None


def quote(value: str) -> str:
    return urllib.parse.quote(value, safe="")
