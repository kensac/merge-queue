<!-- Generated from internal/config/reference.go by
     go test ./internal/config -run TestTheReferenceIsCurrent -update. Do not edit. -->

# Configuration reference

Every key of `.github/merge-queue.toml`. A number marked *needs a reason* is refused without `<key>_reason` beside it, saying why that number: a limit cannot be picked and forgotten. [`examples/merge-queue.toml`](../examples/merge-queue.toml) is a commented starting point.

## [queue]

| key | default | |
|---|---|---|
| `base` | `"main"` | The branch the queue lands on. |
| `label` | `"ready-to-merge"` | Queues a pull request; removing it dequeues it. |
| `hotfix_label` | `"ready-to-merge:hotfix"` | Queues a pull request at the front, ahead of every priority. |
| `batch_branch_prefix` | `"merge-queue/batch-"` | Batch branches are this and the batch's number. |
| `state_branch` | `"merge-queue/state"` | The branch holding the queue's state, outside the base's history. |
| `state_path` | `"state.json"` | The state's file on the state branch. |
| `landing` | `"squash"` | `squash` lands each pull request as one commit; `merge` keeps its commits under a merge commit. |
| `ordering` | `"priority-fifo"` | `priority-fifo` serves by priority, then in queued order; `fifo` by queued order alone. |
| `formation` | `"greedy"` | `greedy` batches every ready entry it may; `single` tests one at a time. |
| `hotfix_preempts` | `false` | A hotfix abandons the batches in flight to be tested first. Off, it is first in line for the next batch. |
| `delete_head_branch` | `true` | Delete a landed pull request's head branch, if it is in this repository. |
| `command_associations` | `["OWNER", "MEMBER", "COLLABORATOR"]` | `/queue` comments are honoured from these author associations only, of GitHub's `OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`, `FIRST_TIME_CONTRIBUTOR`, `FIRST_TIMER`, `MANNEQUIN`, `NONE`. A `MEMBER` or `COLLABORATOR` also needs the triage role or above, which may label a pull request. |
| `freeze_label` | `"merge-queue:freeze"` | While an open issue or pull request carries it (`/queue freeze`), the queue tests but lands nothing. |

## [capacity]

| key | default | |
|---|---|---|
| `runner_concurrency` | `20` | The runner jobs the plan runs at once. Batches tested at once are this over the jobs one batch's workflows run, measured each reconcile. *Needs a reason.* |
| `concurrent_batches` | measured | Batches tested at once, instead of measuring them. *Needs a reason.* |
| `max_batch_size` | none | Most pull requests in one batch. Unset, bisection bounds what a failed batch costs. *Needs a reason.* |

## [checks]

| key | default | |
|---|---|---|
| `workflows` | required | The workflows producing the required checks. They run on each batch's pull request; their jobs on the base are what a batch costs in runner slots. |
| `sources` | `["protection", "branch", "rulesets"]` | Where the required checks are read from, every reconcile. |
| `fallback` | none | Required checks used only when no source reports any. |
| `required` | none | The required checks, listed instead of read from protection, for a repository without it. Not with `sources` or `fallback`. |
| `after_land_dispatch` | none | Workflows dispatched on the base after a landing, since a fast-forward with the workflow token starts none. Each needs a `workflow_dispatch` trigger. |
| `retries` | `0` | Reruns of a failed batch's failed checks before it is bisected; checks that then pass are recorded as flakes. At most 5. *Needs a reason.* |
| `optimistic` | `false` | A later batch that passed lands the batches before it, whose candidates it holds. |
| `pending_failure_depth` | `0` | A failed batch waits while one of this many batches behind it may still pass and land it. *Needs a reason.* |
| `second_stage_workflows` | none | Dispatched on a batch branch once every other required check passed there. With `second_stage_checks`. |
| `second_stage_checks` | none | The required checks the second stage reports. A pull request's own head is judged without them. |

## [admission]

| key | default | |
|---|---|---|
| `reject_patterns` | none | Refuse a pull request whose title or body (its commit message on the base) matches one of these RE2 patterns. |

## [batching]

| key | default | |
|---|---|---|
| `wait` | none | Hold a batch smaller than the bound this long for more entries, as a Go duration (`10m`). At most `24h`. *Needs a reason.* |
| `own_checks` | `"await"` | `await` batches a pull request once its own required checks passed; `concurrent` batches it unless they failed, testing its batch alongside them; `supersede` does too, and cancels its own runs of `[checks] workflows` once it is batched, freeing their runners for the batch. |
| `adaptive` | `false` | Halve the batch size bound after a failed batch; grow it by one per landing. |
| `isolate_label` | none | A pull request carrying it is tested in a batch of its own. |
| `isolate_paths` | none | A pull request changing a path matching one of these globs (`**` spans directories) is tested alone. |

## [priority]

| key | default | |
|---|---|---|
| `levels` | none | Named priority levels and their numbers from -100 to 100, higher served first, like `{ high = 5, low = -5 }`; each is a label, set with `/queue priority <level>`. Level names, like labels, are matched without regard to case, so two that differ only in case are refused. |
| `label_prefix` | `"priority:"` | A level's label is this and its name. |

## [lanes]

| key | default | |
|---|---|---|
| `paths` | none | Lanes by glob, like `{ web = ["web/**"] }`. A batch only holds one lane's pull requests. |
| `command` | none | A command, run with `sh` in the base's checkout, reading the changed files on standard input and printing the lanes. A run is stopped after a minute, and a command that fails or runs out of time fails the reconcile. Not with `paths`. |

## [dashboard]

| key | default | |
|---|---|---|
| `issue` | `false` | Keep an issue up to date with the queue, the batches testing, what landed and was evicted, and charts, with boxes to tick that act on the queue (the trigger they need: README). |
| `label` | `"merge-queue:dashboard"` | The dashboard issue's label. |

## [notify]

| key | default | |
|---|---|---|
| `slack` | none | The environment variable holding a Slack incoming-webhook URL. |
| `discord` | none | The environment variable holding a Discord webhook URL. |
| `ntfy` | none | The environment variable holding an ntfy topic URL. |
| `ntfy_token` | none | The environment variable holding an ntfy access token. Unset in the action step, ntfy is sent nothing and the reconcile warns. |
| `webhook` | none | The environment variable holding a URL that receives signed JSON. |
| `webhook_secret` | none | The environment variable holding the secret signing the webhook's body (`X-Merge-Queue-Signature-256`). Unset in the action step, the webhook is sent nothing and the reconcile warns. |
| `events` | all | The events sent: `landed`, `evicted`, `flaky`, `frozen`, `unfrozen`. |
