"""A merge queue for a repository that cannot use GitHub's own.

GitHub's merge queue needs an organisation-owned repository. A repository
owned by a user account whose branch protection requires every pull request to
be up to date with main has no queue: with many open pull requests, each merge
sends every other one back to rebase and rerun the whole CI. This queue
replaces that loop: a pull request is labelled, and the queue tests it together
with the others on top of main and lands them all at once. It runs as a
GitHub Action in the repository it merges for (README.md says how to call it).

How it works, end to end:

- **Intent lives in labels.** The queue label enqueues a pull request, the
  hotfix label enqueues it at the front, and removing the label dequeues it.
  Comment commands (`/queue`, `/queue hotfix`, `/queue dequeue`) only change
  those labels, so there is one source of truth for what someone asked for.
  They are applied in a job outside the queue's concurrency group (`command`
  mode), because GitHub cancels all but one pending run in a group and a
  command is only in its event until it is a label; the label change then
  dispatches a reconcile.
- **Progress lives in a state file** on its own branch (`store.py`), written
  with compare-and-swap. Everything else is read back from GitHub on every
  run, so a crashed run loses nothing: the next one reconciles.
- **A batch is a branch** built from main with one squashed commit per pull
  request (`gitops.py`), with a pull request into main whose CI judges it:
  branch protection counts required checks only from pull_request runs. When
  they pass, the queue fast-forwards main to that exact commit with the
  workflow token, which cannot bypass protection. The pull request is opened
  with MERGE_QUEUE_TOKEN (the workflow token's pull requests start no CI),
  or by a person when that secret is not set.
- **A run watches its batch** while one is in flight, then hands over to a
  fresh run by dispatch, so nothing waits on GitHub's schedule.
- **A failed batch is bisected** (`engine.py`). Its pull requests are retested
  in halves until a single one fails on its own, which is removed with the
  failing check linked.
- **Policies are pluggable** (`policy.py`): ordering and batch formation are
  chosen by name in the repository's `.github/merge-queue.toml`.

The engine is pure: it turns the state and what GitHub reports into a new
state and a list of effects. `runner.py` performs the effects, or only logs
them in a dry run.

Runs on the runner's system Python (3.11 or later; 3.12 on ubuntu-latest)
with the standard library only, so the action needs no dependency install.
"""
