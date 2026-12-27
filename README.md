# merge-queue

[![Go](https://github.com/kensac/merge-queue/actions/workflows/go.yml/badge.svg?branch=main)](https://github.com/kensac/merge-queue/actions/workflows/go.yml)
[![Release](https://img.shields.io/github/v/release/kensac/merge-queue?sort=semver)](https://github.com/kensac/merge-queue/releases)
[![Licence: MIT](https://img.shields.io/github/license/kensac/merge-queue)](LICENSE)

A merge queue for GitHub repositories that cannot use GitHub's own.

GitHub's merge queue needs a repository owned by an organisation. On a
repository owned by a user account whose branch protection requires every pull
request to be up to date before it merges, each merge sends every other open
pull request back to rebase and rerun CI, and with many open at once nothing
merges. This queue replaces that loop: label a pull request, and the queue tests
it together with the others on top of the base branch and lands them all at
once, by fast-forward, with branch protection still deciding.

It runs as a GitHub Action in the repository it merges for: a single static
binary, downloaded for the runner and checked before it runs, so a run starts
in seconds with nothing to install.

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

## How it works

- **Intent lives in labels.** The queue label enqueues a pull request, the
  hotfix label enqueues it at the front, and removing the label dequeues it.
  Comment commands (`/queue`, `/queue hotfix`, `/queue priority <level>`,
  `/queue dequeue`, `/queue freeze`) only change labels, in a job of their
  own outside the queue's concurrency group, so a cancelled pending run never
  loses one; `/queue status` rewrites the status comment, or says that the
  pull request is not queued. A command is the first thing in its comment: the
  workflow starts no job for a comment that does not begin with `/queue`.
- **A batch is a branch** built from the base with one squashed commit per pull
  request (its title and number as the subject, its body as the message), with
  a pull request into the base named "Merge queue batch N" whose CI judges it.
  When the required checks pass, the queue fast-forwards the base to that exact
  commit with the workflow token, which cannot bypass protection.
- **A failed batch is bisected.** Its pull requests are retested in halves
  until the one that fails on its own is removed, with the failing check
  linked.
- **Progress lives in a state file** on its own branch, written with
  compare-and-swap. Everything else is read back from GitHub on every run, so
  a crashed run loses nothing.
- **A landed pull request is closed**, not merged, with a link to its commit
  on the base, and its branch is deleted. With `[queue] landing = "merge"` a
  batch holds a merge commit per pull request instead, and GitHub shows each
  as merged.
- **The queue keeps a status comment** on each pull request it holds:
  position, batch, CI link, or why it was removed and what to do about it.
- A pull request that changes `.github/workflows` cannot be pushed with the
  workflow token, so the queue removes it and says so: merge it directly.

[docs/design.md](docs/design.md) has the design in full: its vocabulary, the
invariants and how each is tested.

### What else it does

Each is off until configured; [docs/configuration.md](docs/configuration.md)
has every key.

- **Batching:** wait for more entries, size batches adaptively, and test
  risky pull requests (by label or path) alone.
- **No waiting on a pull request's own CI:** `[batching] own_checks =
  "supersede"` batches a pull request as soon as it is labelled and cancels
  its own CI runs, so labelling right after a push costs one CI run, not
  two in a row.
- **Priorities:** named levels, each a label (`priority:high`), set with
  `/queue priority high`; a hotfix goes first.
- **Stacks:** a pull request targeting another's head branch queues behind
  it, batches after it and is retargeted at the base once it lands.
- **Lanes:** path globs, or a command for monorepo tools, keep unrelated
  pull requests out of each other's batches.
- **Flaky checks:** rerun a failed batch's checks before bisecting it, and
  record the ones that pass as flakes.
- **Optimistic landing:** a later batch that passed lands the ones before it.
- **Two check stages:** expensive checks run only on batches whose cheap
  ones passed.
- **Freezes:** `/queue freeze` on any issue stops landing (testing goes on)
  until `/queue unfreeze` there or the issue is closed.
- **Analytics:** every job summary sums up the last week.
- **Dashboard:** with `[dashboard] issue = true`, one issue shows the queue
  at a glance: badges for its state, the batches testing with each check
  and an ETA, the queue, what landed, what was evicted, flaky checks and two
  weeks of charts. Its boxes act: reconcile now, freeze or unfreeze, and
  remove, hotfix or requeue a pull request. Ticking one is an edit of the
  issue, so the workflow needs `issues: types: [edited]` and its command job
  must accept the event (see examples/merge-queue.yml); `check-setup` says
  so when it is missing. Only people who can write to the repository are
  obeyed, and every box is unticked once acted on. Where an Actions policy
  limits the queue's workflow's events, a workflow of its own can run the
  action with `mode: command` on `issues` and `reconcile-workflow:` set to
  the queue's workflow file.
- **Notifications:** Slack, Discord, ntfy, or a webhook taking signed JSON.
- **No branch protection:** list the required checks yourself (see
  [Without branch protection](#without-branch-protection)).

### Compared with GitHub's merge queue

| | this queue | GitHub's merge queue |
|---|---|---|
| Repositories | any you can run Actions in, owned by a user account or an organisation | owned by an organisation; a private one needs GitHub Enterprise Cloud |
| Runs | in your repository's Actions, with your workflow token | on GitHub |
| Your CI runs on | a pull request per batch (`pull_request`) | `merge_group` events |
| State | a JSON file on a branch of your repository | GitHub's |
| Without branch protection | `[checks] required` | not available |

If your repository can use GitHub's merge queue, prefer it: it needs no
workflow of yours to run. This queue is for the repositories that cannot.

## Use it

[docs/getting-started.md](docs/getting-started.md) walks through these steps
from nothing to the first landed pull request, with the repository settings
to change and what the queue says at each stage.
[docs/troubleshooting.md](docs/troubleshooting.md) has the queue's messages
by symptom, and what to do about each.

1. Copy [`examples/merge-queue.toml`](examples/merge-queue.toml) to
   `.github/merge-queue.toml` and name the workflows that produce your
   required checks in `[checks] workflows`.
2. Copy [`examples/merge-queue.yml`](examples/merge-queue.yml) to
   `.github/workflows/merge-queue.yml`. Its `workflow_run` trigger names the
   same workflows, and its `if:` filters events by the labels and batch prefix
   in the configuration. It has two jobs: `command` applies /queue comments
   with `mode: command`, and `reconcile` runs the queue in the `merge-queue`
   concurrency group. Keep comments out of that group: GitHub keeps one
   pending run per group and cancels the rest, and a comment's intent is only
   in its event until it is a label.
3. Optionally add a `MERGE_QUEUE_TOKEN` secret: a fine-grained token with pull
   requests write and no contents access. It opens each batch's pull request,
   because a pull request the workflow token opens starts no CI. Without it
   the run log and the job summary say which batch branch "needs a batch
   pull request", and someone opens it with the command they give:
   `gh pr create --base main --head merge-queue/batch-N --fill`.

4. Optionally tell people what the queue does: `[notify]` names, for Slack,
   Discord, ntfy or a webhook taking signed JSON, the environment variable
   holding its URL. A webhook URL is its own credential, so keep it in a
   repository secret and set the variable on the action's step:

   ```yaml
   - uses: kensac/merge-queue@<sha> # v2.2.0
     env:
       MERGE_QUEUE_SLACK_URL: ${{ secrets.MERGE_QUEUE_SLACK_URL }}
   ```

   Each reconcile sends at most one message to each, once its state is
   saved: what landed, what was evicted and why, flakes, and the queue
   freezing and unfreezing. The webhook's body is
   `{"repository": "o/r", "items": [{"kind": "landed", "text": "..."}]}`,
   signed with `webhook_secret`'s secret in `X-Merge-Queue-Signature-256:
   sha256=<HMAC-SHA256 of the body, hex>`. A failed delivery is a warning
   in the run, never a failed reconcile.

Before every reconcile the action checks that the configuration and the
calling workflow agree (named workflows exist, workflows dispatched after a
landing can be dispatched, the calling workflow filters by the configured
labels, can be dispatched for the watch hand-over, and applies comment
commands with `mode: command` if it receives comments), and fails the run if
they do not. Run the same check in your CI so a pull request that breaks the
wiring fails before it lands:

```
GITHUB_WORKFLOW_REF=owner/repo/.github/workflows/merge-queue.yml@ci \
  go run github.com/kensac/merge-queue/v2/cmd/merge-queue@v2.2.0 check-setup
```

Run it at the release your `uses:` line pins (`@vX.Y.Z`, or `@<sha>` of that
commit), so it reads your configuration as the action does. The module path
ends in `/v2`, as Go requires of a module at a v2 version. v2.0.0 cannot be
installed with `go`; use v2.0.1 or later.

Pin the action by commit, as for any action:
`uses: kensac/merge-queue@<sha> # v2.2.0`.

### How the action gets its binary

Each release commits, before it is tagged, the SHA-256 of every release
binary (`release/checksums.txt`) and a digest of the source they are built
from (`release/source.sha256`). The binaries are reproducible: the same source
and Go toolchain give the same bytes wherever they are built, and the release
workflow refuses to publish binaries that differ from the committed checksums.

When the action runs at a commit whose source matches that digest, it
downloads the release binary for the runner's OS and architecture
(Linux, macOS or Windows; x64 or ARM64) and runs it only if its SHA-256
matches the checksum committed at that same commit, so nothing downloaded is
trusted beyond the commit you pinned. At any other commit (a branch you are
trying, or a commit after a release) it builds the binary from the checkout
with Go instead, which takes about a minute longer.

Each release also carries an SPDX SBOM per binary and a build provenance
attestation: `gh attestation verify merge-queue_linux_amd64 --repo kensac/merge-queue`.

### Inputs

| input | default | |
|---|---|---|
| `mode` | `reconcile` | `reconcile` runs the queue, in a job in the queue's concurrency group; `command` applies the /queue command of an issue_comment event, or the boxes ticked on the dashboard issue in an issues event, in a job outside that group, then dispatches `reconcile-workflow` if that changed something |
| `github-token` | `github.token` | pushes batches and fast-forwards the base |
| `pull-request-token` | empty | opens batch pull requests only |
| `config` | `.github/merge-queue.toml` | relative to the checkout |
| `watch-minutes` | `0` | keep reconciling while a batch is in flight, up to this long, then hand over to a fresh run by dispatch |
| `dry-run` | `false` | log every write instead of making it |
| `reconcile-workflow` | empty | with `mode: command`, the workflow file to dispatch for a reconcile; empty is the calling workflow, which is right when one workflow both reconciles and applies commands |

## Without branch protection

GitHub Free protects no branch of a private repository, by protection or by
rulesets. The queue still works there: list the required checks yourself.

```toml
[checks]
workflows = ["ci.yml"]
required = ["test", "lint"]
```

`required` replaces reading protection (`sources` and `fallback` then do not
apply). A pull request is ready when its own head passed these, and a batch
lands when its candidate passed them; the second stage's checks must be among
them. What changes is who enforces it:

- Nothing on GitHub refuses a fast-forward to a commit that failed. The queue
  checks the verdict itself before it lands (invariant 1), but only the queue
  does.
- Anyone who can write can still push to the base or merge a pull request by
  hand. The queue sees the base move, abandons the batches in flight and
  builds them again, so the CI they ran is spent twice.
- A check named here that no job reports leaves every batch waiting. Name
  checks as GitHub shows them on a pull request (the job's `name`, or its id).

## What it costs in Actions minutes

Public repositories run standard GitHub-hosted runners free. A private one
pays for minutes beyond the plan's included ones, and GitHub bills each job
rounded up to a whole minute, so the queue's own runs count, not just its
CI. With the example workflow:

- **The schedule.** A reconcile every 5 minutes is 288 jobs a day, each
  billed as at least a minute: about 8,600 minutes a month while idle, more
  than GitHub Free includes. On a private repository schedule it hourly
  (`0 * * * *`, about 720 minutes a month): the schedule is only the safety
  net for events GitHub did not deliver, so this costs latency on a missed
  event, never correctness.
- **The watch.** With `watch-minutes: 50` one job keeps reconciling while a
  batch is in flight, so busy hours cost their wall-clock time. Other
  triggers meanwhile wait in the concurrency group or are cancelled before
  they start, which costs nothing. The watch polls each batch's checks
  every five seconds by ETag, which GitHub does not count against the rate
  limit while nothing changed, so it lands within seconds of the last check.
  `watch-minutes: 0` costs about a minute per event instead, and lands a
  batch at the next event after its checks finish rather than at once.
- **Batches.** Each batch runs every `[checks] workflows` workflow once, on
  top of each pull request's own CI (cut short with `own_checks =
  "supersede"` when the pull request is batched before it finishes): 1/b runs per pull request in batches of
  b. A failed batch of n is bisected, up to about 2 log2(n) more runs to find
  the culprit; batches built on it are abandoned and their runs lost, unless
  `optimistic` or `pending_failure_depth` lets them stand. `retries` reruns
  only the failed jobs. A second stage runs only on batches whose first
  stage passed.
- **Commands.** Each `/queue` comment is one short job.

## Troubleshooting

**A labelled pull request does nothing until the next schedule; runs end in
`startup_failure`.** GitHub blocks `pull_request_target` on public
repositories unless an Actions policy allows it. Allow it for the queue's
workflow only, under Settings, Actions, Policies, or with the API:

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
own applies them (see the Dashboard in [What else it does](#what-else-it-does)).
Without the policy the queue still works, from the schedule and CI
completions, a few minutes later.

**A run fails with "the pull-request-token was refused".** The token that
opens batch pull requests was revoked, has expired, or cannot open pull
requests in this repository; the error says which. Batches built meanwhile
wait, and get their pull requests on the first run after the token works.
Without any token the run log says which batch needs a pull request opened
by hand.

To rotate the token: create a new fine-grained token for this repository
only, with Pull requests: read and write and nothing else; store it in the
secret the workflow passes as `pull-request-token` (`gh secret set
MERGE_QUEUE_TOKEN`); dispatch the queue's workflow to check a run succeeds;
then revoke the old token.

## Preview a run

From the root of a checkout of the repository the queue merges for, with `gh`
signed in:

```
go run github.com/kensac/merge-queue/v2/cmd/merge-queue@latest run --dry-run [--assume-labelled 12,15]
```

## Try a change to the queue

Push the change to a branch here, point a branch of the calling repository's
workflow at it (`uses: kensac/merge-queue@<branch>`), and dispatch that
workflow on that branch with `dry_run` set.

## It lands its own changes

This repository lands every pull request through its own queue: label it
`ready-to-merge`. The queue that runs here
([.github/workflows/merge-queue.yml](.github/workflows/merge-queue.yml),
[.github/merge-queue.toml](.github/merge-queue.toml)) is pinned to a release
by commit, never to the branch under test, so a broken change cannot break
the queue that is landing it. Renovate moves the pin with each release.

What may land is decided by the `main` ruleset, which requires this
repository's CI by name (lint, both test jobs, coverage, macOS and Windows,
the release files, `go run` of the module and the e2e dry run). The queue
reads the same list from the ruleset, and the ruleset judges each
fast-forward.

A pull request that changes a workflow is merged by hand, as for any user of
the queue: the workflow token cannot push a workflow change.

## Develop

The queue is written in Go (`cmd/merge-queue`, `internal/`). v1 was Python;
v2 reads the state v1 wrote, and v1 ignores what v2 adds, so a repository can
move between them by its pin.

```
go vet ./... && go test ./...      # about 20s; add -race where cgo is available
go test -short ./...               # skips the two sweeps of the queue's logic
scripts/release-files.sh --check   # release/ matches what this source builds
```

To release: on a branch, run `scripts/release-files.sh vX.Y.Z`, which also
pins the setup in this README and examples/merge-queue.yml to it, commit
that with the changelog, land it, then tag the landed commit `vX.Y.Z`
and push the tag. The release workflow builds, checks, attests and publishes;
a tag with a suffix (`v2.0.0-rc.1`) is a pre-release. A pre-release leaves
the pins on the last release, and the test that checks them skips until the
next release.

## Licence

MIT. See [LICENSE](LICENSE).
