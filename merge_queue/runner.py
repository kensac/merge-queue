"""One reconcile run: observe GitHub, step the engine, perform the effects.

Every effect is idempotent, and the state is saved last, so a run that dies
part way leaves nothing the next run cannot finish:

- a batch branch pushed but never recorded is an orphan, and is deleted;
- main moved but the state not saved: the next run sees main already
  contains the first batch's head and finishes the landing;
- comments are found again by their marker and edited, not duplicated;
- a dispatched workflow is counted, so it is not dispatched twice.

In a dry run every write is logged instead of made, batches are still built
in a local worktree (so conflicts show up in the plan), and nothing is saved.
"""

from __future__ import annotations

import datetime
import hashlib
import logging
from collections.abc import Callable
from dataclasses import dataclass, field

from merge_queue import checks, engine, gitops, status
from merge_queue.checks import Context, RequiredCheck
from merge_queue.config import Config
from merge_queue.engine import BatchDropped, Dequeued, Enqueued, Landed, Observation
from merge_queue.github import GitHub, GitHubError, quote
from merge_queue.model import Batch, CheckReport, PullRequest, State
from merge_queue.policy import get_formation, get_ordering
from merge_queue.store import Store

log = logging.getLogger(__name__)

# The GraphQL API's maximum page size.
PAGE = 100

_PR_FIELDS = """
fragment pr on PullRequest {
  id number state isDraft baseRefName headRefName headRefOid title body url
  autoMergeRequest { enabledAt }
  author { login }
  headRepository { nameWithOwner }
  labels(first: 100) { nodes { name } }
  commits(last: 1) { nodes { commit { oid statusCheckRollup { contexts(first: 100) {
    pageInfo { hasNextPage }
    nodes {
      __typename
      ... on CheckRun { name status conclusion detailsUrl startedAt completedAt databaseId
                        checkSuite { app { databaseId } } }
      ... on StatusContext { context state targetUrl createdAt }
    }
  } } } } }
}
"""


def now() -> str:
    return datetime.datetime.now(datetime.UTC).isoformat(timespec="seconds")


@dataclass
class Plan:
    """What a run decided, for the log and the dry-run report."""

    required: list[str] = field(default_factory=list)
    capacity: int = 0
    capacity_reason: str = ""
    effects: list[str] = field(default_factory=list)
    writes: list[str] = field(default_factory=list)
    errors: list[str] = field(default_factory=list)
    # Batch branches still waiting for someone to open their pull request.
    waiting: list[str] = field(default_factory=list)


class Repo:
    """GitHub reads and writes the queue needs, for one repository."""

    def __init__(self, api: GitHub, pr_api: GitHub, config: Config, dry_run: bool) -> None:
        self.api = api
        self.pr_api = pr_api
        self.config = config
        self.dry_run = dry_run
        self.plan = Plan()
        # Whether batch pull requests can be opened with a token whose events
        # start workflows (MERGE_QUEUE_TOKEN, or a person's token locally).
        self.can_open_pull_requests = False
        # Whether this run may move the base. Only on Actions, with the
        # workflow token: it cannot bypass branch protection, so protection
        # judges every landing. A person's token may be an admin's.
        self.may_land = False
        # Dry run only: pull requests observed as if they carried the queue label.
        self.assume_labelled: frozenset[int] = frozenset()

    # writes ---------------------------------------------------------------

    def write(self, description: str, action: Callable[[], object]) -> object:
        self.plan.writes.append(description)
        if self.dry_run:
            log.info("[dry run] would %s", description)
            return None
        log.info("%s", description)
        return action()

    # required checks --------------------------------------------------------

    def sources(self) -> dict[str, checks.Source]:
        def protection(branch: str):
            try:
                payload = self.api.get(
                    self.api.repo(f"/branches/{quote(branch)}/protection/required_status_checks")
                )
            except GitHubError as error:
                if error.status in (403, 404):
                    return None
                raise
            assert isinstance(payload, dict)
            return checks.from_protection(payload)

        def branch_endpoint(branch: str):
            payload = self.api.get(self.api.repo(f"/branches/{quote(branch)}"))
            assert isinstance(payload, dict)
            protection_info = payload.get("protection")
            if not protection_info or "required_status_checks" not in protection_info:
                return None
            return checks.from_protection(protection_info["required_status_checks"])

        def rulesets(branch: str):
            try:
                rules = self.api.get(self.api.repo(f"/rules/branches/{quote(branch)}"))
            except GitHubError as error:
                if error.status in (403, 404):
                    return None
                raise
            assert isinstance(rules, list)
            return checks.from_rules(rules)

        return {"protection": protection, "branch": branch_endpoint, "rulesets": rulesets}

    def required(self) -> list[RequiredCheck]:
        return checks.discover(
            self.config.base, self.config.check_sources, self.sources(), self.config.fallback_checks
        )

    # reads --------------------------------------------------------------------

    def ref(self, branch: str) -> str:
        payload = self.api.get(self.api.repo(f"/git/ref/heads/{quote(branch)}"))
        assert isinstance(payload, dict)
        return payload["object"]["sha"]

    def contains(self, ancestor: str, descendant: str) -> bool:
        try:
            payload = self.api.get(self.api.repo(f"/compare/{ancestor}...{descendant}"))
        except GitHubError as error:
            if error.status == 404:  # a commit GitHub no longer has
                return False
            raise
        assert isinstance(payload, dict)
        return payload["status"] in ("identical", "ahead")

    def contexts(self, sha: str) -> list[Context]:
        found = [
            Context(
                name=run["name"],
                state=checks.check_run_state(run["status"], run.get("conclusion")),
                app_id=(run.get("app") or {}).get("id"),
                url=run.get("details_url") or run.get("html_url") or "",
                order=(run.get("completed_at") or run.get("started_at") or "", run["id"]),
            )
            for run in self.api.paginate(self.api.repo(f"/commits/{sha}/check-runs"), "check_runs")
        ]
        combined = self.api.get(self.api.repo(f"/commits/{sha}/status"))
        assert isinstance(combined, dict)
        found += [
            Context(
                name=item["context"],
                state=checks.status_state(item["state"]),
                url=item.get("target_url") or "",
                order=(item.get("updated_at") or "", item.get("id", 0)),
            )
            for item in combined.get("statuses", [])
        ]
        return found

    def report(self, sha: str, required: list[RequiredCheck]) -> CheckReport:
        return checks.evaluate(self.contexts(sha), required)

    def pull_requests(
        self, numbers: set[int], required: list[RequiredCheck]
    ) -> dict[int, PullRequest]:
        owner, name = self.api.repository.split("/")
        nodes: list[dict] = []
        cursor = None
        while True:
            data = self.api.graphql(
                "query($owner: String!, $name: String!, $labels: [String!], $cursor: String) {"
                " repository(owner: $owner, name: $name) {"
                f" pullRequests(states: OPEN, labels: $labels, first: {PAGE}, after: $cursor) {{"
                " pageInfo { hasNextPage endCursor } nodes { ...pr } } } }" + _PR_FIELDS,
                {
                    "owner": owner,
                    "name": name,
                    "labels": list(self.config.labels),
                    "cursor": cursor,
                },
            )
            connection = data["repository"]["pullRequests"]
            nodes += connection["nodes"]
            if not connection["pageInfo"]["hasNextPage"]:
                break
            cursor = connection["pageInfo"]["endCursor"]
        missing = sorted((numbers | self.assume_labelled) - {node["number"] for node in nodes})
        if missing:
            aliases = " ".join(f"p{n}: pullRequest(number: {n}) {{ ...pr }}" for n in missing)
            data = self.api.graphql(
                "query($owner: String!, $name: String!) {"
                f" repository(owner: $owner, name: $name) {{ {aliases} }} }}" + _PR_FIELDS,
                {"owner": owner, "name": name},
            )
            nodes += [node for node in data["repository"].values() if node]
        for node in nodes:
            if node["number"] in self.assume_labelled:
                node["labels"]["nodes"].append({"name": self.config.label})
        return {node["number"]: self._pull_request(node, required) for node in nodes}

    def _pull_request(self, node: dict, required: list[RequiredCheck]) -> PullRequest:
        commit_nodes = node["commits"]["nodes"]
        commit = commit_nodes[0]["commit"] if commit_nodes else {"oid": node["headRefOid"]}
        rollup = (commit.get("statusCheckRollup") or {}).get("contexts")
        if (
            rollup is None
            or rollup["pageInfo"]["hasNextPage"]
            or commit["oid"] != node["headRefOid"]
        ):
            contexts = self.contexts(node["headRefOid"])
        else:
            contexts = [_graphql_context(item) for item in rollup["nodes"]]
        return PullRequest(
            number=node["number"],
            head=node["headRefOid"],
            state=node["state"],
            draft=node["isDraft"],
            base=node["baseRefName"],
            labels=frozenset(label["name"] for label in node["labels"]["nodes"]),
            title=node["title"],
            body=node["body"] or "",
            author=(node.get("author") or {}).get("login", ""),
            head_ref=node["headRefName"],
            head_repo=(node.get("headRepository") or {}).get("nameWithOwner"),
            checks=checks.evaluate(contexts, required),
            url=node["url"],
            node_id=node["id"],
            auto_merge=node.get("autoMergeRequest") is not None,
        )

    def workflow_runs(self, workflow: str, sha: str) -> list[dict]:
        return list(
            self.api.paginate(
                self.api.repo(f"/actions/workflows/{quote(workflow)}/runs?head_sha={sha}"),
                "workflow_runs",
            )
        )

    def capacity(self) -> tuple[int, str]:
        """Batches to test at once: runner slots over the jobs one batch's checks take."""
        config = self.config
        if config.concurrent_batches is not None:
            return config.concurrent_batches, "set in .github/merge-queue.toml"
        jobs = 0
        parts = []
        for workflow in config.check_workflows:
            runs = self.api.get(
                self.api.repo(
                    f"/actions/workflows/{quote(workflow)}/runs"
                    f"?branch={quote(config.base)}&status=success&per_page=1"
                )
            )
            assert isinstance(runs, dict)
            if not runs["workflow_runs"]:
                # No successful run to measure: count it as one job, the least it can be.
                jobs += 1
                parts.append(f"{workflow}: unmeasured, counted as 1 job")
                continue
            run = runs["workflow_runs"][0]
            count = sum(
                1
                for job in self.api.paginate(
                    self.api.repo(f"/actions/runs/{run['id']}/jobs"), "jobs"
                )
                if job.get("conclusion") != "skipped"
            )
            jobs += count
            parts.append(f"{workflow}: {count} jobs in run {run['id']}")
        batches = max(1, config.runner_concurrency // max(jobs, 1))
        reason = (
            f"{config.runner_concurrency} concurrent runner jobs / {jobs} jobs per batch "
            f"({'; '.join(parts)})"
        )
        return batches, reason

    # writes ---------------------------------------------------------------------

    def push(self, git: gitops.Git, sha: str, branch: str) -> None:
        self.write(f"push {sha[:7]} to {branch}", lambda: git.push(sha, branch))

    def delete_branch(self, branch: str) -> None:
        def delete():
            try:
                self.api.delete(self.api.repo(f"/git/refs/heads/{quote(branch)}"))
            except GitHubError as error:
                if error.status not in (404, 422):
                    raise

        self.write(f"delete branch {branch}", delete)

    def land(self, batch: Batch) -> bool:
        """Fast-forward the base branch to the batch head. Protection may refuse.

        Always with the workflow token, which cannot bypass protection, so a
        landing happens only when the required checks passed on the batch's
        pull request. Measured 2026-11-29: protection refuses a fast-forward
        whose checks came from dispatched runs, and accepts it once the same
        commit's pull_request checks pass.
        """
        description = f"fast-forward {self.config.base} to {batch.head[:7]} (batch {batch.id})"
        if not self.may_land:
            log.info("%s: left to the run on Actions", description)
            return False
        if self.dry_run:
            self.write(description, lambda: None)
            return False
        try:
            self.write(
                description,
                lambda: self.api.patch(
                    self.api.repo(f"/git/refs/heads/{quote(self.config.base)}"),
                    {"sha": batch.head, "force": False},
                ),
            )
        except GitHubError as error:
            log.error("landing batch %d was refused: %s", batch.id, error)
            return False
        return True

    def pull_request_of(self, batch: Batch) -> dict | None:
        owner = self.api.repository.split("/")[0]
        found = self.api.get(
            self.api.repo(f"/pulls?state=open&head={quote(f'{owner}:{batch.branch}')}&per_page=1")
        )
        return found[0] if isinstance(found, list) and found else None

    def ensure_pull_request(self, batch: Batch) -> str:
        """Open the batch's pull request if it has none; return its URL, or "".

        Branch protection counts required checks only from pull_request runs,
        and a pull request opened with the workflow token starts no run, so it
        is opened with MERGE_QUEUE_TOKEN. Without one the run says so and a
        person opens it (`gh pr create --head <branch>`); everything else,
        landing included, proceeds once it exists.
        """
        existing = self.pull_request_of(batch)
        if existing:
            return existing["html_url"]
        if not self.can_open_pull_requests:
            log.warning(
                "batch %d needs a pull request from %s to start its checks: "
                "set MERGE_QUEUE_TOKEN, or open it by hand",
                batch.id,
                batch.branch,
            )
            self.plan.waiting.append(batch.branch)
            return ""
        listed = "\n".join(f"- #{number}: `{batch.commits[number][:7]}`" for number in batch.prs)
        created = self.write(
            f"open the pull request for {batch.branch}",
            lambda: self.pr_api.post(
                self.pr_api.repo("/pulls"),
                {
                    "title": f"Merge queue batch {batch.id}",
                    "head": batch.branch,
                    "base": self.config.base,
                    "body": "Built by the merge queue (https://github.com/kensac/merge-queue). "
                    "One commit per pull "
                    f"request, landed on {self.config.base} by fast-forward once the required "
                    f"checks pass here:\n\n{listed}\n",
                },
            ),
        )
        return created["html_url"] if isinstance(created, dict) else ""

    def dispatch_after_land(self) -> None:
        for workflow in self.config.after_land_workflows:
            self.write(
                f"dispatch {workflow} on {self.config.base}",
                lambda workflow=workflow: self.api.post(
                    self.api.repo(f"/actions/workflows/{quote(workflow)}/dispatches"),
                    {"ref": self.config.base},
                ),
            )

    def has_dependents(self, branch: str) -> bool:
        """Whether an open pull request targets this branch (a stacked one)."""
        # One result answers the question.
        found = self.api.get(self.api.repo(f"/pulls?state=open&base={quote(branch)}&per_page=1"))
        return bool(found)

    def batch_branches(self) -> list[str]:
        prefix = self.config.batch_branch_prefix
        return [
            ref["ref"].removeprefix("refs/heads/")
            for ref in self.api.paginate(self.api.repo(f"/git/matching-refs/heads/{prefix}"))
        ]

    def comment(self, number: int, comment_id: int | None, body: str) -> int | None:
        if comment_id is None:
            comment_id = self._find_comment(number)
        if comment_id is not None:
            existing = comment_id
            self.write(
                f"edit status comment on #{number}",
                lambda: self.api.patch(
                    self.api.repo(f"/issues/comments/{existing}"), {"body": body}
                ),
            )
            return comment_id
        created = self.write(
            f"comment status on #{number}",
            lambda: self.api.post(self.api.repo(f"/issues/{number}/comments"), {"body": body}),
        )
        return created["id"] if isinstance(created, dict) else None

    def _find_comment(self, number: int) -> int | None:
        for item in self.api.paginate(self.api.repo(f"/issues/{number}/comments")):
            if status.MARKER in (item.get("body") or ""):
                return item["id"]
        return None

    def commit_status(self, sha: str, state: str, description: str, url: str = "") -> None:
        if not sha:
            return
        body = {"state": state, "context": "merge-queue", "description": status.short(description)}
        if url:
            body["target_url"] = url
        self.write(
            f"set merge-queue status {state} on {sha[:7]}",
            lambda: self.api.post(self.api.repo(f"/statuses/{sha}"), body),
        )

    def remove_labels(self, number: int, labels: set[str]) -> None:
        for label in sorted(labels):

            def remove(label=label):
                try:
                    self.api.delete(self.api.repo(f"/issues/{number}/labels/{quote(label)}"))
                except GitHubError as error:
                    if error.status != 404:
                        raise

            self.write(f"remove label {label} from #{number}", remove)

    def add_labels(self, number: int, labels: tuple[str, ...]) -> None:
        if labels:
            self.write(
                f"add labels {', '.join(labels)} to #{number}",
                lambda: self.api.post(
                    self.api.repo(f"/issues/{number}/labels"), {"labels": list(labels)}
                ),
            )

    def disable_auto_merge(self, pr: PullRequest) -> None:
        self.write(
            f"turn off auto-merge on #{pr.number}",
            lambda: self.api.graphql(
                "mutation($id: ID!) { disablePullRequestAutoMerge(input: {pullRequestId: $id})"
                " { clientMutationId } }",
                {"id": pr.node_id},
            ),
        )

    def close(self, number: int) -> None:
        self.write(
            f"close #{number}",
            lambda: self.api.patch(self.api.repo(f"/pulls/{number}"), {"state": "closed"}),
        )

    def ensure_labels(self) -> None:
        colours = {self.config.label: "0e8a16", self.config.hotfix_label: "b60205"}
        for label, colour in colours.items():
            try:
                self.api.get(self.api.repo(f"/labels/{quote(label)}"))
            except GitHubError as error:
                if error.status != 404:
                    raise
                self.write(
                    f"create label {label}",
                    lambda label=label, colour=colour: self.api.post(
                        self.api.repo("/labels"), {"name": label, "color": colour}
                    ),
                )


@dataclass
class RunContext:
    config: Config
    repo: Repo
    store: Store
    git: gitops.Git
    can_push_workflows: bool
    pushes_trigger_workflows: bool


def reconcile(ctx: RunContext) -> Plan:
    """One run."""
    config, repo = ctx.config, ctx.repo
    ordering = get_ordering(config.ordering)
    formation = get_formation(config.formation)
    plan = repo.plan
    repo.ensure_labels()
    state, version = ctx.store.load()
    required = repo.required()
    plan.required = [check.context for check in required]
    log.info("required checks on %s: %s", config.base, ", ".join(plan.required))

    mentioned = set(state.entries) | {n for batch in state.batches for n in batch.prs}
    prs = repo.pull_requests(mentioned, required)
    main = repo.ref(config.base)
    reports = {batch.id: repo.report(batch.head, required) for batch in state.batches}
    landed = set()
    if state.batches and main != state.batches[0].base:
        first = state.batches[0]
        if main == first.head or repo.contains(first.head, main):
            landed.add(first.id)
    observation = Observation(prs, main, reports, landed)
    timestamp = now()

    effects: list[engine.Effect] = engine.sync(state, observation, config, timestamp)
    effects += engine.advance(state, observation, repo.land)
    effects += engine.preempt(state, observation, config, ordering)

    capacity, reason = repo.capacity()
    plan.capacity, plan.capacity_reason = capacity, reason
    log.info("capacity: %d concurrent batch(es): %s", capacity, reason)
    formed: list[str] = []
    while True:
        spec = engine.next_batch(state, observation, config, capacity, ordering, formation)
        if spec is None:
            break
        base, numbers = spec
        batch_id, branch = engine.allocate(state, config)
        candidates = [gitops.Candidate(n, prs[n].head, prs[n].title, prs[n].body) for n in numbers]
        log.info(
            "building batch %d on %s: %s", batch_id, base[:7], ", ".join(f"#{n}" for n in numbers)
        )
        try:
            result = gitops.build(
                ctx.git, base, candidates, can_push_workflows=ctx.can_push_workflows
            )
            if result.commits:
                repo.push(ctx.git, result.head, branch)
        except gitops.GitError as error:
            # The entries stay queued and the next run tries again; what this
            # run already decided is still performed and saved below.
            log.error("could not build or push batch %d: %s", batch_id, error)
            plan.errors.append(f"batch {batch_id}: {error}")
            break
        effects += engine.record_build(state, batch_id, branch, base, result, timestamp)
        if result.commits:
            formed.append(
                f"formed batch {batch_id} on {base[:7]} as {result.head[:7]}: "
                + ", ".join(f"#{n}" for n in result.commits)
            )

    for batch in state.batches:
        repo.ensure_pull_request(batch)

    # GitHub's auto-merge would merge a queued pull request on its own the
    # moment it is mergeable, racing the batch it is in. The queue owns it now.
    for number in sorted(state.entries):
        if prs[number].auto_merge:
            repo.disable_auto_merge(prs[number])
    perform(ctx, effects, prs)
    publish_views(ctx, state, observation, ordering)
    owned = {batch.branch for batch in state.batches}
    for branch in repo.batch_branches():
        if branch not in owned:
            repo.delete_branch(branch)

    plan.effects = [describe(effect) for effect in effects] + formed
    summary = "; ".join(plan.effects) or "no change"
    if ctx.repo.dry_run:
        log.info("[dry run] state not saved")
    else:
        ctx.store.save(state, version, f"merge queue: {summary}"[:200])
    return plan


def perform(ctx: RunContext, effects: list[engine.Effect], prs: dict[int, PullRequest]) -> None:
    repo, config = ctx.repo, ctx.config
    landed_any = False
    for effect in effects:
        if isinstance(effect, Dequeued):
            repo.comment(effect.pr, effect.comment_id, status.removed(effect))
            pr = prs.get(effect.pr)
            if effect.remove_labels and pr is not None:
                repo.remove_labels(effect.pr, set(config.labels) & pr.labels)
            repo.commit_status(effect.head, "failure", f"Removed: {effect.reason.value}")
        elif isinstance(effect, BatchDropped):
            log.info("dropping batch %d: %s", effect.batch.id, effect.why)
            repo.delete_branch(effect.batch.branch)
        elif isinstance(effect, Landed):
            landed_any = True
            for number in effect.batch.prs:
                pr = prs.get(number)
                repo.comment(
                    number,
                    effect.comment_ids.get(number),
                    status.landed(effect, number, repo.api.repository),
                )
                repo.commit_status(
                    effect.heads.get(number, ""), "success", f"Landed in batch {effect.batch.id}"
                )
                if pr is not None:
                    repo.remove_labels(number, set(config.labels) & pr.labels)
                repo.close(number)
                if (
                    pr is not None
                    and config.delete_head_branch
                    and pr.head_repo == repo.api.repository
                    and pr.head_ref != config.base
                    # Deleting a branch another open pull request targets
                    # closes that pull request.
                    and not repo.has_dependents(pr.head_ref)
                ):
                    repo.delete_branch(pr.head_ref)
            repo.delete_branch(effect.batch.branch)
    if landed_any and not ctx.pushes_trigger_workflows:
        repo.dispatch_after_land()


def publish_views(ctx: RunContext, state: State, observation: Observation, ordering) -> None:
    repo = ctx.repo
    for number, view in engine.views(state, observation, ordering).items():
        entry = state.entries[number]
        body = _status_body(ctx, view, observation)
        digest = hashlib.sha256(body.encode()).hexdigest()[:16]
        if digest == entry.status_digest:
            continue
        entry.comment_id = repo.comment(number, entry.comment_id, body)
        repo.commit_status(entry.head, "pending", view.summary)
        entry.status_digest = digest


def refresh_status(ctx: RunContext, number: int) -> bool:
    """Rewrite one pull request's status comment from the saved state and what
    GitHub reports now, without reconciling. False if it is not queued.

    It reads the state and never writes it, so it runs outside the queue's
    concurrency group and is never superseded there. The next reconcile still
    compares against the digest it saved last and rewrites the comment
    whenever what it finds differs from that.
    """
    repo = ctx.repo
    state, _ = ctx.store.load()
    if number not in state.entries:
        return False
    required = repo.required()
    batch = state.batch_of(number)
    observation = Observation(
        prs=repo.pull_requests({number}, required),
        main="",
        reports={batch.id: repo.report(batch.head, required)} if batch else {},
    )
    if number not in observation.prs:
        return False
    view = engine.view(state, observation, get_ordering(ctx.config.ordering), number)
    if view is None:
        return False
    entry = state.entries[number]
    repo.comment(number, entry.comment_id, _status_body(ctx, view, observation))
    repo.commit_status(entry.head, "pending", view.summary)
    return True


def _status_body(ctx: RunContext, view: engine.View, observation: Observation) -> str:
    runs = {}
    if view.batch is not None:
        report = observation.reports.get(view.batch.id)
        if report and report.urls:
            runs[view.batch.id] = next(iter(report.urls.values()))
    return status.queued(view, ctx.repo.api.repository, runs, ctx.config.label)


def describe(effect: engine.Effect) -> str:
    if isinstance(effect, Enqueued):
        return f"enqueued #{effect.pr}"
    if isinstance(effect, Dequeued):
        detail = f" ({effect.detail})" if effect.detail else ""
        return f"removed #{effect.pr}: {effect.reason.value}{detail}"
    if isinstance(effect, BatchDropped):
        return f"dropped batch {effect.batch.id}: {effect.why}"
    return f"landed batch {effect.batch.id} ({', '.join(f'#{n}' for n in effect.batch.prs)})"


def _graphql_context(item: dict) -> Context:
    if item["__typename"] == "CheckRun":
        return Context(
            name=item["name"],
            state=checks.check_run_state(item["status"], item.get("conclusion")),
            app_id=((item.get("checkSuite") or {}).get("app") or {}).get("databaseId"),
            url=item.get("detailsUrl") or "",
            order=(item.get("completedAt") or item.get("startedAt") or "", item["databaseId"]),
        )
    return Context(
        name=item["context"],
        state=checks.status_state(item["state"]),
        url=item.get("targetUrl") or "",
        order=(item.get("createdAt") or "", 0),
    )
