# Changelog

Every release, newest first. Versions follow [semantic versioning](https://semver.org):
the configuration keys, labels, comment commands, status comment and state
file are the interface. Unreleased changes collect under the heading at the
top and become the release's notes.

## Unreleased

### Changed

- A bare `/queue priority` replies with the priority levels to choose from
  instead of hotfixing the pull request. `/queue hotfix` still hotfixes.

### Fixed

- The dashboard no longer offers to requeue a pull request that was evicted
  and has since landed or been closed: an eviction is listed only while it is
  the pull request's newest exit.
- The dashboard lists its flaky checks once, and its 7-day summary is no
  longer inside the 14-day charts.
- Status comments name the configured `[queue] base` instead of `main`, and
  with `landing = "merge"` a queued pull request's comment says it will be
  shown as merged rather than closed. The default `main` and squash landing
  write the same text as before.
- A state branch without the state file (made by hand before the first run,
  or after `state_path` changed) no longer stops the queue while every run
  passes: the first reconcile writes the file onto that branch. A state
  branch GitHub refuses to create now fails the run instead of being taken
  for a race another reconcile won.
- A pull request changing a workflow file whose name has a space or a
  character outside ASCII is left out of its batch as any workflow change
  is, instead of being batched and refused at the push, which held up the
  whole batch on every reconcile. Conflicts name such files correctly too.
- A reconcile that ran after a `[checks] retries` rerun was asked for, but
  before GitHub showed its checks, saw the old failure again: it retried
  once more, or with no retries left evicted or bisected the batch while
  its retry was running. It now waits for the retry.
- A failed or cancelled check is rerun only once its workflow run has
  completed. A required check can fail while other jobs of its workflow
  run are still running, and GitHub refuses to rerun the run until they
  finish; the queue used to ask at once and spend an attempt on the
  refusal. A rerun GitHub refused, for that or for want of
  `actions: write`, is asked for again while the batch has attempts left.
- Cancelled checks count one rerun per attempt, not one per workflow run:
  a cancellation across four workflows abandoned the batch at once, and
  one across three left it no further reruns. A batch's attempt number
  counts the same way. The state records the reruns started
  (`rerun_attempts`).
- While the queue is frozen, batches behind the first still start their
  second stage, and a failed batch of several entries behind the first is
  still bisected at once, instead of both waiting for the freeze to end.
- A batch abandoned because the base moved outside the queue names the
  base branch, not `main`.
- A watch over a first batch that passed but cannot land (the queue is
  frozen, or protection refuses it), or that failed while
  `pending_failure_depth` waits, reconciles every 5 minutes instead of
  every 5 seconds, which ran out the workflow token's rate limit within
  minutes.
- A status comment someone deleted is written again instead of failing
  every reconcile from then on.
- `/queue dequeue` and `/queue priority` remove their labels even when the
  comment's event predates them, as when `/queue` was commented just before.
- A landing protection refuses is a warning in the run's output and job
  summary, and is no longer listed among the actions applied.
- Labels are matched without regard to case, as GitHub matches them. A
  priority level written with capitals, such as `P0`, keeps its spelling, so
  its label `priority:P0` now gives a pull request its priority, and
  `/queue priority p0` finds it. Two level names that differ only in case
  are refused, instead of one silently replacing the other.
- A `[lanes] command` that started other processes, such as a pipeline, is
  stopped with all of them at its one-minute timeout, instead of holding the
  reconcile until they exit.
- The setup check reports a `[checks] second_stage_workflows` file that does
  not exist or has no `workflow_dispatch` trigger, and, with
  `[dashboard] issue` on, a workflow that filters the dashboard's edits by
  an issue label other than `[dashboard] label`. A workflow that does not
  filter them by label still passes.
- `[batching] wait = ""` needs `wait_reason`, like every other value of a
  key the configuration reference says needs a reason.
- A status comment, reply, batch pull request or dashboard issue is no
  longer made twice when GitHub made it but its answer was lost (a 5xx or a
  timeout): the queue no longer sends such a POST again, and the next
  reconcile finds what it made. Status comments left behind this way stayed
  frozen at an old text.
- A required commit status past the 30th on a commit was never read, so the
  batch or pull request waited on it for ever. Every page of commit statuses
  is read now.
- The watch keeps its GitHub client from one reconcile to the next, so
  unchanged reads are answered by ETag rather than paid for again.
- A `[notify] webhook_secret` or `ntfy_token` whose variable is unset in the
  action step is a warning, and that destination is sent nothing. Before,
  the webhook was sent unsigned without a word.
- A Discord message over Discord's 2,000-character limit is cut at a whole
  item and says how many it left out, rather than refused whole.
- A stacked pull request in another lane than the one it is stacked on is
  no longer batched ahead of it while that one's lane is held for more
  entries (`[batching] wait`), hotfix or not: a stack lands in order.
- Under the squash landing, a stack whose pull requests land in one batch
  now deletes the lower one's head branch too (with `[queue]
  delete_head_branch`). It was kept because the pull request above still
  targeted it when the deletion was asked.
- The README and examples/merge-queue.yml pin v2.2.0, not v2.0.1 and v1.2.0,
  which reject or lack `[batching] own_checks` and the dashboard's boxes that
  they configure; `scripts/release-files.sh` now pins them to each release.
- The README's Actions policy allows `issues`, without which the dashboard's
  boxes do nothing, and its Inputs table lists `reconcile-workflow`.

## v2.2.0 (2026-12-10)

Install with `go run github.com/kensac/merge-queue/v2/cmd/merge-queue@v2.2.0`,
or pin the action by this release's commit. Nothing to change to upgrade:
`[batching] own_checks` defaults to `"await"`, as before. With
`"supersede"`, the workflow token needs `actions: write` to cancel runs, as
the example workflow already grants.

### Added

- `[batching] own_checks`: `"concurrent"` batches a pull request without
  waiting for its own checks to pass (they still evict it if they fail), and
  `"supersede"` also cancels its own runs of `[checks] workflows` once it is
  batched, so a pull request labelled right after a push costs one CI run
  before it lands, not two in a row. The default, `"await"`, is as before.
  An entry whose own checks were superseded records it in the state
  (`own_checks_superseded`), and their result no longer evicts it.

### Changed

- The watch polls the first batch's checks every 5 seconds instead of 30,
  asking by ETag so that unchanged answers cost nothing against the rate
  limit (every 30 seconds again with under a quarter of it left): a batch
  lands within seconds of its last check.
- A reconcile reads its snapshot's independent parts at once, taking about
  a second instead of three or four before it lands or builds anything.

## v2.1.0 (2026-12-09)

Install with `go run github.com/kensac/merge-queue/v2/cmd/merge-queue@v2.1.0`,
or pin the action by this release's commit. With `[dashboard] issue = true`,
add the `issues: types: [edited]` trigger and widen the command job's `if:`
in the same change (see examples/merge-queue.yml): the setup check stops the
queue's runs until a workflow handles the dashboard's edits.

### Added

- The dashboard issue is rebuilt: badges for the queue's state, depth,
  landings this week and median wait; batches testing as a table with each
  required check's state and run, how many passed, elapsed time and an ETA
  from recent batches; the queue as a table with lane, priority, stack
  parent and wait; the last ten landings with time in the queue; evicted
  pull requests; flaky checks; and 14-day charts of landings and median
  wait. Long sections fold away.
- The dashboard's boxes act: reconcile now, freeze or unfreeze the queue,
  and remove, hotfix or requeue a pull request. This needs an
  `issues: types: [edited]` trigger and the command job's `if:` to accept
  it (see examples/merge-queue.yml); `check-setup` reports a dashboard
  without it. Only editors with write, maintain or admin permission are
  obeyed; every box is unticked afterwards.
- New `reconcile-workflow` action input (`--reconcile-workflow`): the
  workflow a command dispatches, for a dashboard workflow of its own.
- The dashboard is rewritten at once when its content changes, and at most
  every five minutes when only its times do.

## v2.0.1 (2026-12-07)

Install with `go run github.com/kensac/merge-queue/v2/cmd/merge-queue@v2.0.1`;
the action is unchanged for callers (pin it by this release's commit).

### Fixed

- `go install` and `go run` of the module failed for everyone: a golden
  file's name held an apostrophe, which the module zip refuses. Golden
  files are named with letters, digits and hyphens only, and a test checks
  every tracked file's path as the module proxy does.
- The module path is now `github.com/kensac/merge-queue/v2`, as Go's
  semantic import versioning requires of a v2 module, so
  `go run github.com/kensac/merge-queue/v2/cmd/merge-queue@v2.0.1` resolves.
  An installed binary's `version` is the module's version.

## v2.0.0 (2026-12-07)

The queue in Go, released. Everything v2.0.0-rc.1 had (parity with v1.2.0:
the same labels, commands, status comment, state file and configuration
keys), and the features below, each off until configured
([docs/configuration.md](docs/configuration.md)). The state stays
compatible both ways: v2 reads what v1 wrote, and v1 ignores what v2 adds.

Upgrading from v1: change the pin to this release's commit. The breaking
change is that `[admission] reject_patterns` are now RE2 (Go's regexp), not
Python regular expressions: lookarounds and backreferences are refused at
load, with the pattern named.

### Removed

- v1's Python implementation (`merge_queue/`) and its CI.

### Added

- `[queue] landing = "merge"`: each pull request lands with its own commits
  behind a merge commit, and GitHub shows it as merged. `"squash"`, the
  default, is v1's landing.
- `[checks] retries`: a batch's failed Actions checks are rerun up to that
  many times before it is bisected or its entry evicted; a check that then
  passes is recorded as a flake in the state (the last 200).
- Two check stages: `[checks] second_stage_workflows` are dispatched on a
  batch branch once every required check but `second_stage_checks` passed
  there; a pull request's own head is judged without the second stage.
- Repositories without branch protection: `[checks] required` lists the
  required checks instead of reading protection. The README says what then
  enforces what, and what the queue costs in Actions minutes on a private
  repository (the example's 5-minute schedule alone is about 8,600 billed
  minutes a month; schedule it hourly there).
- Notifications: `[notify]` sends one message per reconcile, after its state
  is saved, to Slack, Discord, ntfy or a generic webhook (JSON signed with
  HMAC-SHA256 in `X-Merge-Queue-Signature-256`) about landings, evictions,
  flakes, and the queue freezing and unfreezing. Each key names the
  environment variable holding the secret URL; a URL in its place is
  refused. A failed delivery is a warning, never a failed reconcile.
- Analytics: the state keeps how the last 500 entries left the queue; every
  job summary sums up the last week (landed, evicted by reason, withdrawn,
  landings, mean batch size, median and 90th percentile wait, flakes by
  check). `[dashboard] issue = true` keeps an issue labelled
  `merge-queue:dashboard` up to date with the queue, the batches testing and
  the same analytics, rewriting it only when it changes.
- Freezes: `/queue freeze` on any issue or pull request adds the freeze
  label (`[queue] freeze_label`, `merge-queue:freeze`); while an open one
  carries it the queue tests but lands nothing, and status comments name it.
  `/queue unfreeze` or closing it ends the freeze. The example workflow now
  runs the command job for comments on issues too.
- `[checks] optimistic`: a batch still testing lands, in one fast-forward,
  as soon as a batch built on it passes. `[checks] pending_failure_depth`:
  a failed batch waits for that many batches behind it and lands through
  one that passes, its failure recorded as a flake. A reconcile that stopped
  after such a landing is completed for every batch it landed.
- A failed batch of several entries behind the first is bisected at once,
  with the batches built on it, instead of when it reaches the front.
- `[lanes]`: `paths` (lane names to globs) or `command` (prints the lanes
  for the changed files on stdin) put pull requests in lanes; a batch only
  holds one lane's, and a lane held for more entries does not hold another.
- Stacks: a pull request targeting another's head branch is queued behind
  it (while that one is queued, or after it landed), batched after it, and
  retargeted at main when it lands; leaving the queue withdraws what is
  stacked on it. Under the squash landing only its own change is applied.
- `[priority] levels`: named priorities, each a label (`priority:high`), set
  by hand or with `/queue priority <level>` (`none` clears it). Only the
  hotfix label is urgent; a hotfix entry's priority is now 1000 in the state.
- `[batching]`: `wait` holds a batch that could grow until its oldest entry
  has waited that long; `adaptive` halves the batch size bound after a
  failure and grows it after each landing; `isolate_label` and
  `isolate_paths` test a pull request in a batch of its own.
- Every batch says why it holds the pull requests it holds, in its formed
  event and its batch pull request.

### Fixed

- On Windows runners the action refused the binary it had downloaded: the
  checksum was read with a backslash before it (#13).

### Changed

- A refused pull request token (expired, revoked, or without access) fails
  the run with what to do about it, and a failed run writes its error to the
  job summary.

- Errors from the standard library and the network now say what the queue
  was doing when they happened.

## v2.0.0-rc.1 (2026-12-07)

The queue rewritten in Go, at parity with v1.2.0, as a pre-release. Same
labels, commands, status comment text, state file and configuration keys:
a repository can move to it and back by changing its pin.

### Added

- The action downloads a prebuilt binary for the runner, checks it against
  the checksums committed at the pinned commit, and builds from source when
  the pinned commit is not a release. Releases are reproducible and carry an
  SBOM and build provenance attestations.
- A required check that was cancelled on a batch from GitHub Actions is
  rerun (its workflow run's failed jobs), up to three times, instead of
  leaving the batch waiting.
- `docs/design.md`: the queue's vocabulary, lifecycles and invariants.

### Fixed

- A tag with a suffix is published as a pre-release.

## v1.2.0 (2026-12-05)

### Changed

- `/queue` comments are applied in a job outside the queue's concurrency
  group, so a comment's intent is not lost when GitHub cancels a pending run
  (#3).

## v1.1.0 (2026-12-05)

### Fixed

- Every form of a `workflow_dispatch` trigger is recognised, and the
  caller's checkout is kept off the Python path.

## v1.0.0 (2026-12-05)

The queue as a reusable action of its own repository, extracted from
kensac/job-scripts: batches tested as pull requests on top of the base and
landed by fast-forward, bisection of failed batches, hotfixes, status
comments and `/queue` commands.
