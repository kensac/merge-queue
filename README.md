# merge-queue

[![Go](https://github.com/kensac/merge-queue/actions/workflows/go.yml/badge.svg?branch=main)](https://github.com/kensac/merge-queue/actions/workflows/go.yml)
[![Release](https://img.shields.io/github/v/release/kensac/merge-queue?sort=semver)](https://github.com/kensac/merge-queue/releases)
[![Licence: MIT](https://img.shields.io/github/license/kensac/merge-queue)](LICENSE)

A merge queue for GitHub repositories that cannot use GitHub's own. It runs
as a GitHub Action in your repository: no app to install, no server to run.

Label a pull request `ready-to-merge`. The queue tests it together with the
other labelled pull requests on top of the base branch, and when the required
checks pass it lands them all at once, by fast-forward, with branch
protection still deciding. A batch that fails is bisected until the pull
request that broke it is found and removed, with the failing check linked.

**It is for you if**

- your repository is owned by a user account, or is private without GitHub
  Enterprise Cloud, so GitHub's merge queue is not offered;
- branch protection requires pull requests to be up to date before merging,
  so every merge sends the other open pull requests back to rebase and rerun
  CI;
- you want the base branch to hold only commits that passed CI exactly as
  they landed.

If your repository can use GitHub's merge queue, use that: see
[the comparison](#compared-with-the-alternatives).

[Quickstart](#quickstart) ·
[Using the queue](#using-the-queue) ·
[How it works](#how-it-works) ·
[What else it does](#what-else-it-does) ·
[Compared with the alternatives](#compared-with-the-alternatives) ·
[Troubleshooting](#troubleshooting) ·
[The action](#the-action) ·
[Help and contributing](#help-and-contributing)

## Quickstart

[docs/getting-started.md](docs/getting-started.md) walks through these steps
in detail, with the repository settings to change and what the queue says at
each stage.

With Go installed, `init` writes the two files of steps 1 and 2 for you, and
`doctor` checks the whole setup and says how to fix what is missing:

```sh
go run github.com/kensac/merge-queue/v2/cmd/merge-queue@latest init
go run github.com/kensac/merge-queue/v2/cmd/merge-queue@latest doctor
```

Or do it by hand. You need a CI workflow that runs on `pull_request`, and a base branch whose
protection (or ruleset) requires that workflow's checks. No protection? See
[Without branch protection](#without-branch-protection). Run the commands
from the root of your repository, with [`gh`](https://cli.github.com) signed
in.

**1. Add the configuration**, `.github/merge-queue.toml`. One key is
required: the files, under `.github/workflows`, of the workflows that report
your required checks.

```toml
[checks]
workflows = ["ci.yml"]
```

Every other key has a default: the base is `main` and the label is
`ready-to-merge`. If your default branch has another name, add a `[queue]`
table with `base = "<name>"` under it.

**2. Add the workflow**, `.github/workflows/merge-queue.yml`. This copies
the example at the latest release and pins the action to that release's
commit:

```sh
tag=$(gh release view --repo kensac/merge-queue --json tagName --jq .tagName)
sha=$(gh api "repos/kensac/merge-queue/commits/$tag" --jq .sha)
mkdir -p .github/workflows
curl -fsSL "https://raw.githubusercontent.com/kensac/merge-queue/$tag/examples/merge-queue.yml" |
  sed "s|merge-queue@<commit> # .*|merge-queue@$sha # $tag|" > .github/workflows/merge-queue.yml
```

Open it and replace `CI`, in the `workflow_run` trigger and in the
`reconcile` job's `if:`, with the `name:` of your CI workflow. If yours is
already named `CI`, there is nothing to edit.

**3. Add a token that opens batch pull requests.** A pull request the
workflow's own token opens starts no CI, so the queue opens each batch's
pull request with a token of yours. Create a
[fine-grained personal access token](https://github.com/settings/personal-access-tokens/new)
for this repository only, with **Pull requests: Read and write** and nothing
else, and store it:

```sh
gh secret set MERGE_QUEUE_TOKEN
```

It cannot push: every push and every landing is made with the workflow
token, which cannot bypass branch protection.

**4. Commit both files to the default branch and start the queue once:**

```sh
gh workflow run merge-queue.yml
```

This first run checks that the configuration and the workflow agree, and
creates the labels. A pull request that adds or changes a workflow cannot go
through the queue, so merge this one yourself.

**5. Queue a pull request:** add the `ready-to-merge` label, or comment
`/queue`. You will then see, in order:

1. A status comment on the pull request, which the queue keeps up to date.
   It starts as `Queued, position 1 of 1`, and says that the pull request
   joins a batch once its own required checks pass.
2. A pull request named `Merge queue batch 1`, from the branch
   `merge-queue/batch-1`, holding one squashed commit per queued pull
   request. Your CI runs on it, and the status comment names the batch and
   links to its CI.
3. When the required checks pass, `main` fast-forwards to that commit. The
   status comment says `landed on main as <commit>`, the pull request is
   closed with a link to its commit, and its branch is deleted.

On a public repository, GitHub may block the `pull_request_target` trigger:
if labelling does nothing until the next scheduled run, see
[Troubleshooting](#troubleshooting). On a private repository, read
[what the queue costs in Actions minutes](docs/actions.md#what-it-costs-in-actions-minutes)
before you leave the five-minute schedule on.

To see what the queue would do without it writing anything, run a preview
from a checkout of your repository (it needs Go, and `gh` signed in):

```sh
go run github.com/kensac/merge-queue/v2/cmd/merge-queue@latest run --dry-run --assume-labelled 12,15
```

`--assume-labelled` plans as if those pull requests, here 12 and 15, carried
the label; leave it out to preview the queue as it is.

## Using the queue

Intent lives in labels. Comment commands only change labels, so either works,
and the labels on a pull request always say what was asked for.

| to | label | or comment |
|---|---|---|
| queue a pull request | add `ready-to-merge` | `/queue` |
| queue it at the front | add `ready-to-merge:hotfix` | `/queue hotfix` |
| take it out | remove the label | `/queue dequeue` |
| set its priority (with `[priority] levels`) | add `priority:<level>` | `/queue priority <level>`, or `none` to clear it |
| rewrite its status comment, or hear that it is not queued | | `/queue status` |
| stop landing, while testing goes on | add `merge-queue:freeze` to any open issue | `/queue freeze` on that issue |
| start landing again | remove it, or close the issue | `/queue unfreeze` there |

A command is the first thing in its comment. The queue obeys one only from
the repository's owner, and from members and collaborators who may label a
pull request (`[queue] command_associations`), and reacts to the comment with
a thumbs-up once it has applied it. Every label name is a configuration key.

Pushing to a queued pull request takes it out of the queue: what was
labelled is no longer what would land. Label it again to queue the new
commits.

## How it works

```mermaid
flowchart LR
    labelled([pull request labelled]) --> queued[queued]
    queued -->|its own checks passed, or at once| batch[in a batch]
    batch -->|batch checks passed| landed([landed: base fast-forwarded])
    batch -->|batch failed| bisected[bisected into halves]
    bisected --> batch
    bisected -->|fails on its own| evicted([evicted, with the failing check])
    queued -->|label removed, closed, pushed to| withdrawn([withdrawn])
```

- **A batch is a branch** built from the base with one squashed commit per
  pull request (its title and number as the subject, its body as the
  message), and a pull request into the base named "Merge queue batch N"
  whose CI judges it. When the required checks pass, the queue fast-forwards
  the base to that exact commit with the workflow token, which cannot bypass
  protection.
- **A failed batch is bisected.** Its pull requests are retested in halves
  until the one that fails on its own is removed, with the failing check
  linked. The others land.
- **A landed pull request is closed**, not merged, with a link to its commit
  on the base, and its branch is deleted. With `[queue] landing = "merge"`
  each pull request lands under a merge commit instead, and GitHub shows it
  as merged.
- **Every run reconciles everything.** Events only decide when a run
  happens, so a missed event costs latency, never correctness. Progress
  lives in a state file on its own branch, written with compare-and-swap;
  everything else is read back from GitHub, so a crashed run loses nothing.
- **The queue never runs a pull request's code.** It merges commits with git
  and pushes the result; your CI tests it.
- **Every departure has a reason**, written in the pull request's status
  comment with what to do about it. While the pull request is queued, the
  comment has its position, its batch and the CI link.

[docs/design.md](docs/design.md) has the design in full: its vocabulary, the
invariants and how each is tested.

## What else it does

Each is off until configured, except those that need nothing.
[docs/configuration.md](docs/configuration.md) lists every key with its
default, and
[`examples/merge-queue.toml`](examples/merge-queue.toml) is a commented
configuration to copy from.

| feature | what it does | configure |
|---|---|---|
| Batching | Wait for more pull requests to share one CI run, shrink batches after a failure, and test risky pull requests (by label or path) alone. | [`[batching]`](docs/configuration.md#batching) `wait`, `adaptive`, `isolate_label`, `isolate_paths` |
| No waiting on a pull request's own CI | Batch a pull request as soon as it is labelled; `supersede` also cancels its own CI runs, so labelling right after a push costs one CI run, not two in a row. | [`[batching]`](docs/configuration.md#batching) `own_checks` |
| Priorities | Named levels, each a label; a hotfix goes ahead of all of them. | [`[priority]`](docs/configuration.md#priority) `levels` |
| Stacks | A pull request targeting another's head branch queues behind it, batches after it and is retargeted at the base once it lands. | nothing |
| Lanes | Path globs, or a command for monorepo tools, keep unrelated pull requests out of each other's batches. | [`[lanes]`](docs/configuration.md#lanes) `paths` or `command` |
| Flaky checks | Rerun a failed batch's checks before bisecting it, and record the ones that then pass as flakes. | [`[checks]`](docs/configuration.md#checks) `retries` |
| Optimistic landing | A later batch that passed lands the batches before it. | [`[checks]`](docs/configuration.md#checks) `optimistic`, `pending_failure_depth` |
| Two check stages | Expensive checks run only on batches whose cheap ones passed. | [`[checks]`](docs/configuration.md#checks) `second_stage_workflows`, `second_stage_checks` |
| Workflows after a landing | Dispatch a build or a deploy on the base, since a fast-forward made with the workflow token starts none. | [`[checks]`](docs/configuration.md#checks) `after_land_dispatch` |
| Admission rules | Refuse a pull request whose title or body, its commit message on the base, matches a pattern. | [`[admission]`](docs/configuration.md#admission) `reject_patterns` |
| Freezes | `/queue freeze` on any issue stops landing, while testing goes on, until `/queue unfreeze` there or the issue is closed. | nothing |
| Dashboard | One issue shows the queue at a glance, with boxes to tick that act on it. See [Dashboard](#dashboard). | [`[dashboard]`](docs/configuration.md#dashboard) `issue` |
| Notifications | Tell Slack, Discord, ntfy or a webhook what landed and what was evicted. See [Notifications](#notifications). | [`[notify]`](docs/configuration.md#notify) |
| Analytics | Every job summary sums up the last week: landings, evictions, waits and flakes. | nothing |
| No branch protection | List the required checks yourself. See [Without branch protection](#without-branch-protection). | [`[checks]`](docs/configuration.md#checks) `required` |

A number that bounds the queue (`wait`, `retries`, `max_batch_size` and the
like) needs a `<key>_reason` beside it saying why that number, or the queue
refuses to start: a limit cannot be picked and forgotten.

### Without branch protection

GitHub Free protects no branch of a private repository, by protection or by
rulesets. The queue still works there: list the required checks yourself,
named as GitHub shows them on a pull request (the job's `name`, or its id).

```toml
[checks]
workflows = ["ci.yml"]
required = ["test", "lint"]
```

A pull request is ready when its own head passed these, and a batch lands
when its commit passed them. What changes is who enforces it:

- Nothing on GitHub refuses a fast-forward to a commit that failed. The queue
  checks the verdict itself before it lands, but only the queue does.
- Anyone who can write can still push to the base or merge a pull request by
  hand. The queue sees the base move, abandons the batches in flight and
  builds them again, so the CI they ran is spent twice.
- A check named here that no job reports leaves every batch waiting.

With a second stage, list its checks here too: `second_stage_checks` must be
among `required`.

### Dashboard

```toml
[checks]
workflows = ["ci.yml"]

[dashboard]
issue = true
```

The queue keeps one issue, labelled `merge-queue:dashboard`, up to date:
badges for its state, the batches testing with each check and an ETA, the
queue, what landed, what was evicted, flaky checks and two weeks of charts.
Its boxes act: reconcile now, freeze or unfreeze, and remove, hotfix or
requeue a pull request. Ticking one is an edit of the issue, so the workflow
needs the `issues: types: [edited]` trigger and a command job that accepts
it, as the example workflow has; the setup check says so when it is missing.
Only people who can write to the repository are obeyed, and every box is
unticked once acted on.

### Notifications

```toml
[checks]
workflows = ["ci.yml"]

[notify]
slack = "MERGE_QUEUE_SLACK_URL"
```

Each `[notify]` value names the environment variable holding the URL, never
the URL: a webhook URL is its own credential. Keep it in a repository secret
and set the variable on the action's step:

```yaml
- uses: kensac/merge-queue@<sha> # v2.3.0
  env:
    MERGE_QUEUE_SLACK_URL: ${{ secrets.MERGE_QUEUE_SLACK_URL }}
```

Each run sends at most one message to each destination, once its state is
saved: what landed, what was evicted and why, flakes, and the queue freezing
and unfreezing. `discord`, `ntfy` (with `ntfy_token`) and `webhook` work the
same way. The webhook's body is
`{"repository": "o/r", "items": [{"kind": "landed", "text": "..."}]}`, signed
with `webhook_secret`'s secret in
`X-Merge-Queue-Signature-256: sha256=<HMAC-SHA256 of the body, hex>`. A
failed delivery is a warning in the run, never a failed run.

## Compared with the alternatives

**GitHub's merge queue.** If your repository can use it, prefer it: it needs
no workflow of yours to run. This queue is for the repositories that cannot.

| | this queue | GitHub's merge queue |
|---|---|---|
| Repositories | any you can run Actions in, owned by a user account or an organisation | owned by an organisation; a private one needs GitHub Enterprise Cloud |
| Runs | in your repository's Actions, with your workflow token | on GitHub |
| Your CI runs on | a pull request per batch (`pull_request`) | `merge_group` events |
| State | a JSON file on a branch of your repository | GitHub's |
| Without branch protection | `[checks] required` | not available |

**Hosted queues and merge bots** (Mergify, Aviator, Trunk, Graphite and
others) are GitHub Apps run by a vendor. You install the app and grant it
access; the queue's decisions and state are then in their service, which
costs you no Actions minutes for the queue itself and no workflow to
maintain. This queue is the opposite trade: nothing is installed and nothing
leaves your repository. It is a workflow you can read, running with your
workflow token under your branch protection, and what it costs is
[Actions minutes](docs/actions.md#what-it-costs-in-actions-minutes). Choose a
hosted queue if you would rather rely on a vendor than own a workflow.

**Auto-merge with a bot that updates branches** takes pull requests one at
a time: each is brought up to date with the base, runs CI alone and merges,
so ten pull requests cost ten CI runs in a row. A queue tests them together,
in one run when they pass.

## Troubleshooting

[docs/troubleshooting.md](docs/troubleshooting.md) has every message by
symptom; these are the ones met most.

The queue says what is wrong in one of three places: the pull request's
status comment (why it left the queue), the run's log and job summary (what
the queue could not do), and the `Check the setup` step, which fails a run
whose configuration and workflow disagree.

| you see | what it means, and what to do |
|---|---|
| Labelling does nothing until the next scheduled run; runs end in `startup_failure` | GitHub blocked `pull_request_target`. See [below](#pull_request_target-is-blocked). |
| `/queue` does nothing | The comment's author is not the owner, or a member or collaborator who may label pull requests (the run log says `ignoring /queue`), the command is not the first thing in the comment, or the workflow is not on the default branch yet: GitHub runs `issue_comment` workflows from there. |
| Status: `Queued, position N of M; this PR's own checks are waiting on: ...` | By default a pull request joins a batch once its own required checks passed. A check that never reports is one no workflow runs on the pull request: make its name match the job's. `[batching] own_checks = "concurrent"` batches without waiting. |
| Run summary: `Waiting: merge-queue/batch-N needs a batch pull request` | No `MERGE_QUEUE_TOKEN`, so nothing opened the batch's pull request and its CI never started. Add the token (Quickstart, step 3), or open it by hand: `gh pr create --base main --head merge-queue/batch-N --fill`. |
| Run fails: `the pull-request-token was refused` | The token expired, was revoked, or cannot open pull requests here; the error says which. See [below](#rotate-the-pull-request-token). |
| Run fails: `could not discover any check requirement` | The base branch has no required status checks the queue can read. Require your CI's checks in branch protection or a ruleset, or list them in `[checks] required`. |
| Setup check: `.github/workflows/<name>` `... does not exist` | `[checks] workflows` (or `after_land_dispatch`, `second_stage_workflows`) names a file that is not in `.github/workflows`. Use the file's name, not the workflow's `name:`. |
| Setup check: `... does not filter events by '<name>'` | You renamed a label or the batch branch prefix in the configuration and not in the workflow's `if:` conditions. Use the same names in both. |
| Setup check: `... has no workflow_dispatch` | The queue's workflow, and every workflow the queue dispatches, needs a `workflow_dispatch` trigger. |
| Run fails: `[...] <key> needs <key>_reason saying why` | A number that bounds the queue needs its reason beside it: add `<key>_reason = "..."`. |
| Removed: `it changes .github/workflows, which the workflow token cannot push` | GitHub lets no workflow token push a workflow change. Merge that pull request yourself. |
| Removed: `it does not apply cleanly` | It conflicts with the base, or with a pull request ahead of it. Rebase it and label it again. |
| Removed: `a required check failed on the pull request's own head` | Its own CI failed before it was batched. Fix it, or rerun the check if it is flaky, and label it again. |
| Removed: `its batch failed and it failed again when tested on its own` | Bisection found it: the linked check fails with this pull request alone on top of the base. Fix it and label it again; for flaky checks, see `[checks] retries`. |
| Removed: `new commits were pushed after it was queued` | The queue lands what was labelled, not what came after. Label it again. |
| Run warning: `landing batch N: ...` | Branch protection refused the fast-forward; GitHub's reason follows. The batch stays, and the next run tries again. |
| A landed pull request shows as closed, not merged | That is squash landing: its change is on the base as one commit, linked from the status comment. `[queue] landing = "merge"` keeps its commits and shows it as merged. |
| A workflow that runs on pushes to the base did not run after a landing | A push made with the workflow token starts no workflow. Give it a `workflow_dispatch` trigger and name it in `[checks] after_land_dispatch`. |

### pull_request_target is blocked

GitHub blocks `pull_request_target` on public repositories unless an Actions
policy allows it. Allow it for the queue's workflow only, under Settings,
Actions, Policies, or with the API:

```
gh api -X POST repos/OWNER/REPO/actions/policies --input - <<'JSON'
{
  "name": "Allow pull_request_target for the merge queue",
  "enforcement": "active",
  "conditions": {"workflow_path": {"include": [".github/workflows/merge-queue.yml"], "exclude": []}},
  "rules": [{"type": "restrict_action_events", "parameters": {"allowed_events":
    ["pull_request_target", "issue_comment", "issues", "workflow_run", "schedule", "workflow_dispatch"]}}]
}
JSON
```

`allowed_events` is an allowlist: name every event the workflow uses. Leave
out `issues` and the dashboard's boxes do nothing, unless a workflow of its
own runs the action with `mode: command` on `issues` and
`reconcile-workflow:` set to the queue's workflow file. Without the policy
the queue still works, from the schedule and CI completions, a few minutes
later.

### Rotate the pull request token

Batches built while the token is refused wait, and get their pull requests
on the first run after it works. Create a new fine-grained token for this
repository only, with Pull requests: read and write and nothing else; store
it in the secret the workflow passes as `pull-request-token`
(`gh secret set MERGE_QUEUE_TOKEN`); dispatch the queue's workflow to check
a run succeeds; then revoke the old token.

### Check the setup in your CI

Before every reconcile the action checks that the configuration and the
calling workflow agree, and fails the run if they do not. Run the same check
in your CI, so a pull request that breaks the wiring fails before it lands:

```
GITHUB_WORKFLOW_REF=owner/repo/.github/workflows/merge-queue.yml@ci \
  go run github.com/kensac/merge-queue/v2/cmd/merge-queue@v2.3.0 check-setup
```

Run it at the release your `uses:` line pins (`@vX.Y.Z`, or `@<sha>` of that
commit), so it reads your configuration as the action does. The module path
ends in `/v2`, as Go requires of a module at a v2 version. v2.0.0 cannot be
installed with `go`; use v2.0.1 or later.

## The action

Pin the action by commit, as for any action:
`uses: kensac/merge-queue@<sha> # v2.3.0`. The action downloads the release
binary for the runner (Linux, macOS or Windows; x64 or ARM64) and runs it
only if its SHA-256 matches the checksum committed at the commit you pinned,
so a run starts in seconds and trusts nothing beyond that commit.
[docs/actions.md](docs/actions.md) says how, what the example workflow's two
jobs are for, and what the queue costs in Actions minutes.

| input | default | |
|---|---|---|
| `mode` | `reconcile` | `reconcile` runs the queue, in a job in the queue's concurrency group; `command` applies the /queue command of an issue_comment event, or the boxes ticked on the dashboard issue in an issues event, in a job outside that group, then dispatches `reconcile-workflow` if that changed something |
| `github-token` | `github.token` | pushes batches and fast-forwards the base |
| `pull-request-token` | empty | opens batch pull requests only |
| `config` | `.github/merge-queue.toml` | relative to the checkout |
| `watch-minutes` | `0` | keep reconciling while a batch is in flight, up to this long, then hand over to a fresh run by dispatch |
| `dry-run` | `false` | log every write instead of making it |
| `reconcile-workflow` | empty | with `mode: command`, the workflow file to dispatch for a reconcile; empty is the calling workflow, which is right when one workflow both reconciles and applies commands |

## Help and contributing

- **A question, or something that does not work:**
  [open an issue](https://github.com/kensac/merge-queue/issues), with the
  status comment or the failing run's summary: they say what the queue
  decided and why.
- **What changed between releases:** [CHANGELOG.md](CHANGELOG.md).
- **Contributing:** [CONTRIBUTING.md](CONTRIBUTING.md) has the layout of the
  code and how to make a change, and
  [docs/maintaining.md](docs/maintaining.md) how this repository tests,
  lands and releases its own changes: through its own queue.

## Licence

MIT. See [LICENSE](LICENSE).
