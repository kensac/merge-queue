# merge-queue

A merge queue for GitHub repositories that cannot use GitHub's own.

GitHub's merge queue needs a repository owned by an organisation. On a
repository owned by a user account whose branch protection requires every pull
request to be up to date before it merges, each merge sends every other open
pull request back to rebase and rerun CI, and with many open at once nothing
merges. This queue replaces that loop: label a pull request, and the queue tests
it together with the others on top of the base branch and lands them all at
once, by fast-forward, with branch protection still deciding.

It runs as a GitHub Action in the repository it merges for, on the runner's
system Python with the standard library only.

## How it works

- **Intent lives in labels.** The queue label enqueues a pull request, the
  hotfix label enqueues it at the front, and removing the label dequeues it.
  Comment commands (`/queue`, `/queue hotfix`, `/queue dequeue`) only change
  those labels, in a job of their own outside the queue's concurrency group,
  so a cancelled pending run never loses one; `/queue status` rewrites the
  status comment there too.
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
  on the base, and its branch is deleted.
- **The queue keeps a status comment** on each pull request it holds:
  position, batch, CI link, or why it was removed.
- A pull request that changes `.github/workflows` cannot be pushed with the
  workflow token, so the queue removes it and says so: merge it directly.

`merge_queue/__init__.py` has the design in full.

## Use it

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
   the run log says "needs a pull request", and someone opens it:
   `gh pr create --base main --head merge-queue/batch-N --fill`.

Before every reconcile the action checks that the configuration and the
calling workflow agree (named workflows exist, workflows dispatched after a
landing can be dispatched, the calling workflow filters by the configured
labels, can be dispatched for the watch hand-over, and applies comment
commands with `mode: command` if it receives comments), and fails the run if
they do not. Run the same check in your CI so a pull request that breaks the
wiring fails before it lands:

```
GITHUB_WORKFLOW_REF=owner/repo/.github/workflows/merge-queue.yml@ci \
  PYTHONPATH=/path/to/merge-queue python3 -P -m merge_queue check-setup
```

Pin the action by commit, as for any action:
`uses: kensac/merge-queue@<sha> # v1.2.0`.

### Inputs

| input | default | |
|---|---|---|
| `mode` | `reconcile` | `reconcile` runs the queue; `command` applies the /queue command of an issue_comment event, then dispatches the calling workflow if a label changed |
| `github-token` | `github.token` | pushes batches and fast-forwards the base |
| `pull-request-token` | empty | opens batch pull requests only |
| `config` | `.github/merge-queue.toml` | relative to the checkout |
| `watch-minutes` | `0` | keep reconciling while a batch is in flight, up to this long, then hand over to a fresh run by dispatch |
| `dry-run` | `false` | log every write instead of making it |

## Preview a run

From the root of a checkout of the repository the queue merges for, with `gh`
signed in:

```
PYTHONPATH=/path/to/merge-queue python3 -m merge_queue run --dry-run [--assume-labelled 12,15]
```

## Try a change to the queue

Push the change to a branch here, point a branch of the calling repository's
workflow at it (`uses: kensac/merge-queue@<branch>`), and dispatch that
workflow on that branch with `dry_run` set.

## Develop

The queue is being rewritten in Go (`cmd/merge-queue`, `internal/`), with the
same configuration, labels, commands, comments and state file. Until v2.0.0
the action still runs the Python implementation in `merge_queue/`.

```
go vet ./... && go test ./...      # Go; add -race where cgo is available
uvx ruff check && uvx ruff format --check
uvx pytest                         # Python
```

## Licence

MIT. See [LICENSE](LICENSE).
