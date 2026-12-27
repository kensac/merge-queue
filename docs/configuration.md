<!-- Generated from internal/config/reference.go and guide.go by
     go test ./internal/config -run TestTheReferenceIsCurrent -update. Do not edit. -->

# Configuration reference

The queue reads `.github/merge-queue.toml` from the repository it merges for. One key is required, so this is a whole configuration:

```toml
[checks]
workflows = ["ci.yml"]
```

`workflows` names the workflow files, in `.github/workflows`, whose jobs are your required checks. It has no default because they are the repository's own, and a batch is judged by nothing else. Every other key has the default shown below, and is left out until you want something else.

- [Recipes](#recipes): whole files for the common setups.
- [Say which checks judge a batch](#say-which-checks-judge-a-batch)
- [Name the base branch, the labels and who may comment](#name-the-base-branch-the-labels-and-who-may-comment)
- [Choose how a pull request lands](#choose-how-a-pull-request-lands)
- [Let some pull requests go first](#let-some-pull-requests-go-first)
- [Size the batches, and how many test at once](#size-the-batches-and-how-many-test-at-once)
- [Keep unrelated pull requests apart](#keep-unrelated-pull-requests-apart)
- [Live with flaky or expensive checks](#live-with-flaky-or-expensive-checks)
- [See what the queue is doing](#see-what-the-queue-is-doing)
- [Move what the queue keeps in the repository](#move-what-the-queue-keeps-in-the-repository)
- [When the configuration is refused](#when-the-configuration-is-refused)
- [Every key, by table](#every-key-by-table)

## Recipes

Each is a complete file to copy to `.github/merge-queue.toml`, and each is loaded by the tests. [`examples/merge-queue.toml`](../examples/merge-queue.toml) is a longer file, with comments on most keys.

- [`minimal.toml`](../examples/recipes/minimal.toml): The smallest configuration: the one required key.
- [`no-branch-protection.toml`](../examples/recipes/no-branch-protection.toml): A repository with no branch protection: the required checks, listed.
- [`monorepo-lanes.toml`](../examples/recipes/monorepo-lanes.toml): A monorepo: lanes by path, and paths tested alone.
- [`hotfix-and-priorities.toml`](../examples/recipes/hotfix-and-priorities.toml): Hotfixes that go first, and named priorities.
- [`stacks.toml`](../examples/recipes/stacks.toml): Stacked pull requests, landed in order.
- [`flaky-checks.toml`](../examples/recipes/flaky-checks.toml): Flaky checks: rerun before bisecting.
- [`notifications.toml`](../examples/recipes/notifications.toml): Slack, Discord, ntfy or a webhook told what landed and what was evicted.

## Numbers need a reason

A number that bounds the queue, marked *needs a reason* below, is refused without `<key>_reason` beside it, a string saying why that number: a limit cannot be picked and forgotten.

```toml
[checks]
workflows = ["ci.yml"]
retries = 1
retries_reason = "the browser tests time out about once a week; one rerun clears it"
```

## Say which checks judge a batch

`workflows` is the one key every configuration sets. The required checks themselves are read from GitHub unless you list them.

| key | type | default | |
|---|---|---|---|
| `[checks]` `workflows` | list of strings | required | The workflows producing the required checks. They run on each batch's pull request; their jobs on the base are what a batch costs in runner slots.<br>Example: `workflows = ["ci.yml"]` |
| `[checks]` `required` | list of strings | none | The required checks, listed instead of read from protection, for a repository without it. Not with `sources` or `fallback`.<br>Example: `required = ["test", "lint"]` |
| `[checks]` `sources` | list of strings | `["protection", "branch", "rulesets"]` | Where the required checks are read from, every reconcile.<br>Example: `sources = ["rulesets"]` |
| `[checks]` `fallback` | list of strings | none | Required checks used only when no source reports any.<br>Example: `fallback = ["test"]` |

## Name the base branch, the labels and who may comment

The calling workflow's `if:` filters name `label` and `hotfix_label` too, so rename them in both; the action's setup check fails the run when they disagree.

| key | type | default | |
|---|---|---|---|
| `[queue]` `base` | string | `"main"` | The branch the queue lands on.<br>Example: `base = "trunk"` |
| `[queue]` `label` | string | `"ready-to-merge"` | Queues a pull request; removing it dequeues it.<br>Example: `label = "queue"` |
| `[queue]` `hotfix_label` | string | `"ready-to-merge:hotfix"` | Queues a pull request at the front, ahead of every priority.<br>Example: `hotfix_label = "queue:hotfix"` |
| `[queue]` `freeze_label` | string | `"merge-queue:freeze"` | While an open issue or pull request carries it (`/queue freeze`), the queue tests but lands nothing.<br>Example: `freeze_label = "queue:freeze"` |
| `[queue]` `command_associations` | list of strings | `["OWNER", "MEMBER", "COLLABORATOR"]` | `/queue` comments are honoured from these author associations only, of GitHub's `OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`, `FIRST_TIMER`, `MANNEQUIN`, `NONE`. A `MEMBER` or `COLLABORATOR` also needs the triage role or above, which may label a pull request.<br>Example: `command_associations = ["OWNER", "MEMBER"]` |

## Choose how a pull request lands

| key | type | default | |
|---|---|---|---|
| `[queue]` `landing` | string | `"squash"` | `squash` lands each pull request as one commit; `merge` keeps its commits under a merge commit.<br>Example: `landing = "merge"` |
| `[queue]` `delete_head_branch` | true or false | `true` | Delete a landed pull request's head branch, if it is in this repository.<br>Example: `delete_head_branch = false` |
| `[checks]` `after_land_dispatch` | list of strings | none | Workflows dispatched on the base after a landing, since a fast-forward with the workflow token starts none. Each needs a `workflow_dispatch` trigger.<br>Example: `after_land_dispatch = ["deploy.yml"]` |
| `[admission]` `reject_patterns` | list of strings | none | Refuse a pull request whose title or body (its commit message on the base) matches one of these RE2 patterns.<br>Example: `reject_patterns = ["(?im)^co-authored-by:"]` |

## Let some pull requests go first

A hotfix needs no key: its label puts a pull request ahead of every priority.

| key | type | default | |
|---|---|---|---|
| `[priority]` `levels` | inline table | none | Named priority levels and their numbers from -100 to 100, higher served first, like `{ high = 5, low = -5 }`; each is a label, set with `/queue priority <level>`. Level names, like labels, are matched without regard to case, so two that differ only in case are refused.<br>Example: `levels = { high = 10, low = -10 }` |
| `[priority]` `label_prefix` | string | `"priority:"` | A level's label is this and its name.<br>Example: `label_prefix = "p:"` |
| `[queue]` `hotfix_preempts` | true or false | `false` | A hotfix abandons the batches in flight to be tested first. Off, it is first in line for the next batch.<br>Example: `hotfix_preempts = true` |
| `[queue]` `ordering` | string | `"priority-fifo"` | `priority-fifo` serves by priority, then in queued order; `fifo` by queued order alone.<br>Example: `ordering = "fifo"` |

## Size the batches, and how many test at once

Unset, a batch takes every ready pull request, and the queue tests as many batches at once as the runners have room for.

| key | type | default | |
|---|---|---|---|
| `[queue]` `formation` | string | `"greedy"` | `greedy` batches every ready entry it may; `single` tests one at a time.<br>Example: `formation = "single"` |
| `[capacity]` `max_batch_size` | whole number | none | Most pull requests in one batch. Unset, bisection bounds what a failed batch costs. *Needs a reason.*<br>Example: `max_batch_size = 8` with `max_batch_size_reason = "a failed batch of 8 is bisected in three more rounds, as long as we will wait"` |
| `[capacity]` `runner_concurrency` | whole number | `20` | The runner jobs the plan runs at once. Batches tested at once are this over the jobs one batch's workflows run, measured each reconcile. *Needs a reason.*<br>Example: `runner_concurrency = 40` with `runner_concurrency_reason = "the Pro plan runs 40 jobs at once"` |
| `[capacity]` `concurrent_batches` | whole number | measured | Batches tested at once, instead of measuring them. *Needs a reason.*<br>Example: `concurrent_batches = 2` with `concurrent_batches_reason = "the preview environment the checks deploy to holds two builds"` |
| `[batching]` `wait` | string, a duration | none | Hold a batch smaller than the bound this long for more entries, as a Go duration (`10m`). At most `24h`. *Needs a reason.*<br>Example: `wait = "5m"` with `wait_reason = "CI takes 20 minutes; five more often doubles a batch"` |
| `[batching]` `own_checks` | string | `"await"` | `await` batches a pull request once its own required checks passed; `concurrent` batches it unless they failed, testing its batch alongside them; `supersede` does too, and cancels its own runs of `[checks] workflows` once it is batched, freeing their runners for the batch.<br>Example: `own_checks = "supersede"` |
| `[batching]` `adaptive` | true or false | `false` | Halve the batch size bound after a failed batch; grow it by one per landing.<br>Example: `adaptive = true` |
| `[batching]` `isolate_label` | string | none | A pull request carrying it is tested in a batch of its own.<br>Example: `isolate_label = "merge-queue:isolate"` |
| `[batching]` `isolate_paths` | list of strings | none | A pull request changing a path matching one of these globs (`**` spans directories) is tested alone.<br>Example: `isolate_paths = ["db/migrations/**"]` |

## Keep unrelated pull requests apart

For a monorepo: a batch holds one lane's pull requests, so a failure is bisected among them only.

| key | type | default | |
|---|---|---|---|
| `[lanes]` `paths` | inline table | none | Lanes by glob, like `{ web = ["web/**"] }`. A batch only holds one lane's pull requests.<br>Example: `paths = { web = ["web/**"], api = ["api/**", "proto/**"] }` |
| `[lanes]` `command` | string | none | A command, run with `sh` in the base's checkout, reading the changed files on standard input and printing the lanes. A run is stopped after a minute, and a command that fails or runs out of time fails the reconcile. Not with `paths`.<br>Example: `command = "scripts/merge-queue-lanes"` |

## Live with flaky or expensive checks

| key | type | default | |
|---|---|---|---|
| `[checks]` `retries` | whole number | `0` | Reruns of a failed batch's failed checks before it is bisected; checks that then pass are recorded as flakes. At most 5. *Needs a reason.*<br>Example: `retries = 1` with `retries_reason = "the browser tests time out about once a week; one rerun clears it"` |
| `[checks]` `pending_failure_depth` | whole number | `0` | A failed batch waits while one of this many batches behind it may still pass and land it. *Needs a reason.*<br>Example: `pending_failure_depth = 1` with `pending_failure_depth_reason = "a batch behind a flaky one passes more often than not"` |
| `[checks]` `optimistic` | true or false | `false` | A later batch that passed lands the batches before it, whose candidates it holds.<br>Example: `optimistic = true` |
| `[checks]` `second_stage_workflows` | list of strings | none | Dispatched on a batch branch once every other required check passed there. With `second_stage_checks`.<br>Example: `second_stage_workflows = ["e2e.yml"]` |
| `[checks]` `second_stage_checks` | list of strings | none | The required checks the second stage reports. A pull request's own head is judged without them.<br>Example: `second_stage_checks = ["e2e"]` |

## See what the queue is doing

Each `[notify]` value names the environment variable holding a URL or secret, never the secret itself: set the variable on the action's step in the reconcile job from a repository secret. The calling workflow filters the dashboard's edits by its `label`, so rename that in both.

| key | type | default | |
|---|---|---|---|
| `[dashboard]` `issue` | true or false | `false` | Keep an issue up to date with the queue, the batches testing, what landed and was evicted, and charts, with boxes to tick that act on the queue (the trigger they need: README).<br>Example: `issue = true` |
| `[dashboard]` `label` | string | `"merge-queue:dashboard"` | The dashboard issue's label.<br>Example: `label = "queue:dashboard"` |
| `[notify]` `slack` | string | none | The environment variable holding a Slack incoming-webhook URL.<br>Example: `slack = "MERGE_QUEUE_SLACK_URL"` |
| `[notify]` `discord` | string | none | The environment variable holding a Discord webhook URL.<br>Example: `discord = "MERGE_QUEUE_DISCORD_URL"` |
| `[notify]` `ntfy` | string | none | The environment variable holding an ntfy topic URL.<br>Example: `ntfy = "MERGE_QUEUE_NTFY_URL"` |
| `[notify]` `ntfy_token` | string | none | The environment variable holding an ntfy access token. Unset in the action step, ntfy is sent nothing and the reconcile warns.<br>Example: `ntfy_token = "MERGE_QUEUE_NTFY_TOKEN"` |
| `[notify]` `webhook` | string | none | The environment variable holding a URL that receives signed JSON.<br>Example: `webhook = "MERGE_QUEUE_WEBHOOK_URL"` |
| `[notify]` `webhook_secret` | string | none | The environment variable holding the secret signing the webhook's body (`X-Merge-Queue-Signature-256`). Unset in the action step, the webhook is sent nothing and the reconcile warns.<br>Example: `webhook_secret = "MERGE_QUEUE_WEBHOOK_SECRET"` |
| `[notify]` `events` | list of strings | all | The events sent: `landed`, `evicted`, `flaky`, `frozen`, `unfrozen`.<br>Example: `events = ["landed", "evicted"]` |

## Move what the queue keeps in the repository

The defaults suit unless a branch of yours already has one of these names. The calling workflow's `if:` filters name `batch_branch_prefix` too, so rename it in both.

| key | type | default | |
|---|---|---|---|
| `[queue]` `batch_branch_prefix` | string | `"merge-queue/batch-"` | Batch branches are this and the batch's number.<br>Example: `batch_branch_prefix = "queue/batch-"` |
| `[queue]` `state_branch` | string | `"merge-queue/state"` | The branch holding the queue's state, outside the base's history.<br>Example: `state_branch = "queue/state"` |
| `[queue]` `state_path` | string | `"state.json"` | The state's file on the state branch.<br>Example: `state_path = "queue.json"` |

## When the configuration is refused

The action checks the configuration before every reconcile (its *Check the setup* step) and fails the run, changing nothing, when it is refused. The run's log has `Error: .github/merge-queue.toml:` and what is wrong: every name it does not know and every value it refuses. For example:

| mistake | the queue says |
|---|---|
| A misspelt key | `unknown keys in [checks]: "workflow" (did you mean "workflows"?)` |
| A key under the wrong table | `unknown keys in [queue]: "max_batch_size" (a [capacity] key)` |
| A number with no reason | `[checks] retries needs retries_reason saying why` |
| A value that is not one of the choices | `[queue] landing: unknown landing style "rebase"; known: merge, squash` |

## Every key, by table

Each key is described under its goal, above.

### `[queue]`

`base`, `label`, `hotfix_label`, `batch_branch_prefix`, `state_branch`, `state_path`, `landing`, `ordering`, `formation`, `hotfix_preempts`, `delete_head_branch`, `command_associations`, `freeze_label`

### `[capacity]`

`runner_concurrency`, `concurrent_batches`, `max_batch_size`

### `[checks]`

`workflows`, `sources`, `fallback`, `required`, `after_land_dispatch`, `retries`, `optimistic`, `pending_failure_depth`, `second_stage_workflows`, `second_stage_checks`

### `[admission]`

`reject_patterns`

### `[batching]`

`wait`, `own_checks`, `adaptive`, `isolate_label`, `isolate_paths`

### `[priority]`

`levels`, `label_prefix`

### `[lanes]`

`paths`, `command`

### `[dashboard]`

`issue`, `label`

### `[notify]`

`slack`, `discord`, `ntfy`, `ntfy_token`, `webhook`, `webhook_secret`, `events`
