"""The merge queue's configuration, commands, check verdicts and batch builds."""

from __future__ import annotations

import subprocess
from pathlib import Path

import pytest

from merge_queue import checks, commands, config, gitops, setup
from merge_queue.checks import Context, DiscoveryError, RequiredCheck
from merge_queue.model import Reason, Verdict

ROOT = Path(__file__).resolve().parents[1]
REQUIRED = [RequiredCheck("check", 15368), RequiredCheck("scan")]
# The one section every configuration needs.
CHECKS = {"checks": {"workflows": ["ci.yml"]}}


# configuration --------------------------------------------------------------


def _repository(tmp_path, workflows):
    for name, text in workflows.items():
        path = tmp_path / ".github/workflows" / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
    return tmp_path


def _caller():
    return (ROOT / "examples/merge-queue.yml").read_text()


def test_the_example_configuration_and_workflow_are_a_working_setup(tmp_path):
    loaded = config.load(ROOT / "examples/merge-queue.toml")
    root = _repository(
        tmp_path,
        {
            "merge-queue.yml": _caller(),
            **{name: "on: pull_request\n" for name in loaded.check_workflows},
        },
    )
    assert setup.problems(root, loaded, root / ".github/workflows/merge-queue.yml") == []


def test_a_configured_workflow_that_does_not_exist_is_a_problem(tmp_path):
    loaded = config.parse({"checks": {"workflows": ["ci.yml", "scan.yml"]}})
    root = _repository(tmp_path, {"ci.yml": "on: pull_request\n"})
    assert setup.problems(root, loaded, None) == [
        ".github/workflows/scan.yml is named in the configuration and does not exist"
    ]


def test_a_workflow_dispatched_after_landing_must_be_dispatchable(tmp_path):
    loaded = config.parse(
        {"checks": {"workflows": ["ci.yml"], "after_land_dispatch": ["build.yml", "deploy.yml"]}}
    )
    root = _repository(
        tmp_path,
        {
            "ci.yml": "on: pull_request\n",
            "build.yml": "on:\n  push:\n",
            "deploy.yml": "on:\n  workflow_dispatch:\n",
        },
    )
    assert setup.problems(root, loaded, None) == [
        ".github/workflows/build.yml is dispatched after landing and has no workflow_dispatch"
    ]


def test_the_calling_workflow_must_filter_by_the_configured_names(tmp_path):
    loaded = config.parse({"queue": {"label": "queue-me"}, "checks": {"workflows": ["ci.yml"]}})
    root = _repository(tmp_path, {"ci.yml": "", "merge-queue.yml": _caller()})
    assert setup.problems(root, loaded, root / ".github/workflows/merge-queue.yml") == [
        ".github/workflows/merge-queue.yml does not filter events by 'queue-me'"
    ]


@pytest.mark.parametrize(
    ("text", "expected"),
    [
        ("on:\n  workflow_dispatch:\n", True),
        ("on:\n  workflow_dispatch:\n    inputs: {}\n", True),
        ("on: [push, workflow_dispatch]\n", True),
        ("on: workflow_dispatch\n", True),
        ("'on':\n  - push\n  - workflow_dispatch\n", True),
        ("on:\n  push:\n", False),
        ("on: [push]\n# workflow_dispatch: later\n", False),
    ],
)
def test_every_form_of_a_dispatch_trigger_is_recognised(text, expected):
    assert setup.dispatchable(text) is expected


def test_the_calling_workflow_must_be_dispatchable_to_hand_over(tmp_path):
    loaded = config.parse(CHECKS)
    caller = _caller().replace("  workflow_dispatch:\n", "")
    root = _repository(tmp_path, {"ci.yml": "", "merge-queue.yml": caller})
    assert setup.problems(root, loaded, root / ".github/workflows/merge-queue.yml") == [
        ".github/workflows/merge-queue.yml has no workflow_dispatch to hand over to"
    ]


def test_the_calling_workflow_is_read_from_the_workflow_ref(tmp_path, monkeypatch):
    monkeypatch.setenv(
        "GITHUB_WORKFLOW_REF", "owner/repo/.github/workflows/queue.yml@refs/heads/main"
    )
    assert setup.calling_workflow(tmp_path) == tmp_path / ".github/workflows/queue.yml"
    monkeypatch.delenv("GITHUB_WORKFLOW_REF")
    assert setup.calling_workflow(tmp_path) is None


def test_a_bounding_number_without_a_reason_is_refused():
    with pytest.raises(config.ConfigError, match="max_batch_size_reason"):
        config.parse({"capacity": {"max_batch_size": 4}, **CHECKS})
    parsed = config.parse(
        {"capacity": {"max_batch_size": 4, "max_batch_size_reason": "why"}, **CHECKS}
    )
    assert parsed.max_batch_size == 4


@pytest.mark.parametrize(
    "data",
    [
        {"queue": {"typo": 1}},
        {"nonsense": {}},
        {"queue": {"label": "same", "hotfix_label": "same"}},
        {"capacity": {"runner_concurrency": 0, "runner_concurrency_reason": "x"}},
        {"admission": {"reject_patterns": ["("]}},
        {"checks": {"workflows": []}},
    ],
)
def test_malformed_configuration_is_refused(data):
    with pytest.raises(config.ConfigError):
        config.parse({**CHECKS, **data})


def test_the_smallest_configuration_names_its_check_workflows():
    assert config.parse(CHECKS).check_workflows == ("ci.yml",)


# commands -------------------------------------------------------------------


@pytest.mark.parametrize(
    ("body", "command"),
    [
        ("/queue", commands.Command.ENQUEUE),
        ("  /queue  \nthanks", commands.Command.ENQUEUE),
        ("/queue hotfix", commands.Command.HOTFIX),
        ("/queue dequeue", commands.Command.DEQUEUE),
        ("/queue remove", commands.Command.DEQUEUE),
        ("/queue status", commands.Command.STATUS),
        ("looks good", None),
        ("", None),
        ("see /queue later", None),
    ],
)
def test_commands_parse_from_the_first_line(body, command):
    assert commands.parse(body) is command


def test_an_unknown_command_says_what_is_known():
    with pytest.raises(commands.UnknownCommand, match="/queue hotfix"):
        commands.parse("/queue launch")


def test_commands_only_change_labels():
    cfg = config.Config()
    assert commands.label_change(commands.Command.ENQUEUE, cfg).add == (cfg.label,)
    assert commands.label_change(commands.Command.HOTFIX, cfg).add == (cfg.hotfix_label,)
    assert set(commands.label_change(commands.Command.DEQUEUE, cfg).remove) == set(cfg.labels)
    assert commands.label_change(commands.Command.STATUS, cfg) == commands.LabelChange()
    assert commands.authorised("OWNER", cfg)
    assert not commands.authorised("NONE", cfg)


# check verdicts -------------------------------------------------------------


def run(name, state, app=15368, order=1, url=""):
    return Context(name, state, app, url or f"https://ci/{name}/{order}", ("t", order))


def test_all_required_checks_passing_is_success():
    report = checks.evaluate([run("check", "success"), run("scan", "success", None)], REQUIRED)
    assert report.verdict is Verdict.SUCCESS


def test_a_missing_required_check_is_pending_never_success():
    report = checks.evaluate([run("check", "success")], REQUIRED)
    assert report.verdict is Verdict.PENDING
    assert report.pending == ("scan",)


def test_the_newest_run_of_a_check_decides():
    contexts = [
        run("check", "failure", order=1),
        run("check", "success", order=2),
        run("scan", "success"),
    ]
    assert checks.evaluate(contexts, REQUIRED).verdict is Verdict.SUCCESS
    contexts = [
        run("check", "success", order=2),
        run("check", "failure", order=3),
        run("scan", "success"),
    ]
    report = checks.evaluate(contexts, REQUIRED)
    assert report.verdict is Verdict.FAILURE
    assert report.urls["check"] == "https://ci/check/3"


def test_a_check_from_the_wrong_app_does_not_count():
    contexts = [run("check", "success", app=999), run("scan", "success")]
    assert checks.evaluate(contexts, REQUIRED).verdict is Verdict.PENDING


def test_a_cancelled_run_is_pending():
    report = checks.evaluate([run("check", "cancelled"), run("scan", "success")], REQUIRED)
    assert report.verdict is Verdict.PENDING
    assert report.pending == ("check (cancelled)",)


def test_judging_against_no_required_checks_is_an_error():
    with pytest.raises(DiscoveryError):
        checks.evaluate([run("check", "success")], [])


@pytest.mark.parametrize(
    ("status", "conclusion", "state"),
    [
        ("in_progress", None, "pending"),
        ("COMPLETED", "SUCCESS", "success"),
        ("completed", "skipped", "success"),
        ("completed", "cancelled", "cancelled"),
        ("completed", "timed_out", "failure"),
        ("completed", "action_required", "failure"),
    ],
)
def test_check_run_states(status, conclusion, state):
    assert checks.check_run_state(status, conclusion) == state


def test_discovery_unions_classic_protection_and_rulesets():
    calls = []

    def source(result):
        def read(branch):
            calls.append(result)
            return result

        return read

    registry = {
        "protection": source(None),
        "branch": source([RequiredCheck("check")]),
        "rulesets": source([RequiredCheck("scan", 7), RequiredCheck("check", 15368)]),
    }
    found = checks.discover("main", ["protection", "branch", "rulesets"], registry, [])
    assert found == [RequiredCheck("check", 15368), RequiredCheck("scan", 7)]


def test_discovery_skips_the_second_classic_endpoint_once_one_answered():
    registry = {
        "protection": lambda branch: [RequiredCheck("check")],
        "branch": lambda branch: pytest.fail("must not be read"),
    }
    assert checks.discover("main", ["protection", "branch"], registry, []) == [
        RequiredCheck("check")
    ]


def test_discovery_falls_back_only_when_nothing_was_readable_and_never_to_nothing():
    unreadable = {"protection": lambda branch: None}
    assert checks.discover("main", ["protection"], unreadable, ["check"]) == [
        RequiredCheck("check")
    ]
    with pytest.raises(DiscoveryError):
        checks.discover("main", ["protection"], unreadable, [])


def test_protection_payloads_parse_with_and_without_apps():
    assert checks.from_protection(
        {"contexts": ["a"], "checks": [{"context": "a", "app_id": 5}]}
    ) == [RequiredCheck("a", 5)]
    assert checks.from_protection({"contexts": ["a"]}) == [RequiredCheck("a")]
    rules = [
        {"type": "pull_request"},
        {
            "type": "required_status_checks",
            "parameters": {"required_status_checks": [{"context": "b"}]},
        },
    ]
    assert checks.from_rules(rules) == [RequiredCheck("b")]


# batch builds against a real repository --------------------------------------


def git(cwd, *args):
    return subprocess.run(
        ["git", *args], cwd=cwd, check=True, capture_output=True, text=True
    ).stdout.strip()


@pytest.fixture
def remote(tmp_path, monkeypatch):
    """A bare remote with main and four pull request heads, and a clone of it.

    Git reads no global or system configuration here, so a developer's hooks
    or commit signing cannot change what the build does or how long it takes.
    """
    monkeypatch.setenv("GIT_CONFIG_GLOBAL", str(tmp_path / "gitconfig"))
    monkeypatch.setenv("GIT_CONFIG_NOSYSTEM", "1")
    origin = tmp_path / "origin.git"
    work = tmp_path / "work"
    git(tmp_path, "init", "--quiet", "--bare", "-b", "main", str(origin))
    git(tmp_path, "init", "--quiet", "-b", "main", str(work))
    for key, value in (("user.name", "Author"), ("user.email", "author@example.com")):
        git(work, "config", key, value)
    (work / "shared.txt").write_text("base\n")
    git(work, "add", ".")
    git(work, "commit", "--quiet", "-m", "base")
    base = git(work, "rev-parse", "HEAD")
    heads = {}

    def pull_request(number, path, content):
        git(work, "checkout", "--quiet", "-B", f"pr{number}", base)
        target = work / path
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content)
        git(work, "add", ".")
        git(work, "commit", "--quiet", "-m", f"work on {number}")
        heads[number] = git(work, "rev-parse", "HEAD")
        git(work, "push", "--quiet", str(origin), f"HEAD:refs/pull/{number}/head")

    pull_request(1, "one.txt", "one\n")
    pull_request(2, "shared.txt", "two\n")
    pull_request(3, "shared.txt", "three\n")
    pull_request(4, ".github/workflows/x.yml", "on: push\n")
    git(work, "push", "--quiet", str(origin), f"{base}:refs/heads/main")
    clone = tmp_path / "clone"
    git(tmp_path, "clone", "--quiet", str(origin), str(clone))
    return clone, base, heads


def candidate(number, heads, body=""):
    return gitops.Candidate(number, heads[number], f"Change {number}", body)


def test_each_pull_request_becomes_one_squashed_commit_with_its_title(remote):
    clone, base, heads = remote
    result = gitops.build(
        gitops.Git(clone),
        base,
        [candidate(1, heads, "Why.\r\n\r\n# kept heading"), candidate(2, heads)],
        can_push_workflows=False,
    )
    assert list(result.commits) == [1, 2]
    log = git(clone, "log", "--format=%s|%an|%cn", f"{base}..{result.head}").splitlines()
    assert log == [
        "Change 2 (#2)|Author|github-actions[bot]",
        "Change 1 (#1)|Author|github-actions[bot]",
    ]
    assert (
        git(clone, "log", "-1", "--format=%B", result.commits[1])
        == "Change 1 (#1)\n\nWhy.\n\n# kept heading"
    )
    assert git(clone, "rev-parse", f"{result.commits[2]}^") == result.commits[1]


def test_a_conflicting_pull_request_is_skipped_and_the_rest_still_build(remote):
    clone, base, heads = remote
    result = gitops.build(
        gitops.Git(clone),
        base,
        [candidate(2, heads), candidate(3, heads), candidate(1, heads)],
        can_push_workflows=False,
    )
    assert list(result.commits) == [2, 1]
    reason, detail = result.skipped[3]
    assert reason is Reason.CONFLICT
    assert detail == "conflicts with pull requests ahead of it in this batch in shared.txt"
    assert git(clone, "show", f"{result.head}:shared.txt") == "two"


def test_a_conflict_with_main_itself_says_so(remote):
    clone, base, heads = remote
    first = gitops.build(gitops.Git(clone), base, [candidate(2, heads)], can_push_workflows=False)
    result = gitops.build(
        gitops.Git(clone), first.head, [candidate(3, heads)], can_push_workflows=False
    )
    assert result.skipped[3] == (Reason.CONFLICT, "conflicts with the base branch in shared.txt")


def test_a_workflow_change_needs_a_token_that_can_push_it(remote):
    clone, base, heads = remote
    refused = gitops.build(gitops.Git(clone), base, [candidate(4, heads)], can_push_workflows=False)
    assert refused.skipped[4][0] is Reason.WORKFLOW_CHANGE
    assert refused.head == base
    allowed = gitops.build(gitops.Git(clone), base, [candidate(4, heads)], can_push_workflows=True)
    assert list(allowed.commits) == [4]


def test_a_pull_request_that_moved_since_it_was_queued_is_skipped(remote):
    clone, base, _heads = remote
    stale = gitops.Candidate(1, base, "Change 1", "")
    result = gitops.build(gitops.Git(clone), base, [stale], can_push_workflows=False)
    assert result.skipped[1][0] is Reason.NEW_PUSH


def test_a_pull_request_already_on_the_base_has_no_changes(remote):
    clone, base, heads = remote
    first = gitops.build(gitops.Git(clone), base, [candidate(1, heads)], can_push_workflows=False)
    again = gitops.build(
        gitops.Git(clone), first.head, [candidate(1, heads)], can_push_workflows=False
    )
    assert again.skipped[1][0] is Reason.NO_CHANGES


def test_building_leaves_the_checkout_untouched(remote):
    clone, base, heads = remote
    before = git(clone, "status", "--porcelain"), git(clone, "rev-parse", "HEAD")
    gitops.build(
        gitops.Git(clone),
        base,
        [candidate(1, heads), candidate(3, heads)],
        can_push_workflows=False,
    )
    assert (git(clone, "status", "--porcelain"), git(clone, "rev-parse", "HEAD")) == before
    assert git(clone, "worktree", "list").count("\n") == 0
