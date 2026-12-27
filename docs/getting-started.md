# Getting started

From a repository without the queue to its first landed pull request. It
takes two files and about five minutes, plus one run of your CI.

You need:

- a repository on GitHub you can administer, with Actions enabled;
- a CI workflow there that runs on `pull_request` and reports the checks a
  change must pass;
- [`gh`](https://cli.github.com), signed in, for the commands below.

If the repository can use GitHub's own merge queue, use that instead: the
[README](../README.md) says when this queue is the better fit.

## 1. Say which checks a change must pass

The queue lands a batch when the base branch's required checks have passed
on it. It reads them from GitHub on every run, so there is one list and it
is GitHub's.

**If you can protect the base branch**, require the checks there: under
Settings, Rules, Rulesets (or Settings, Branches for classic branch
protection), add a rule for the base branch with "Require status checks to
pass" and choose your CI's checks. This project's own repository uses a
ruleset with three rules: restrict deletions, block force pushes, and
require status checks. The queue lands with the workflow's own token, which
cannot bypass a rule, so GitHub refuses any landing the rules do not allow.

**If you cannot** (GitHub Free protects no branch of a private repository),
list the checks in the configuration in step 2 instead:

```toml
[checks]
workflows = ["ci.yml"]
required = ["test", "lint"]
```

Name each check as GitHub shows it on a pull request: the job's `name`, or
its id when it has none. The [README](../README.md) says, under "Without
branch protection", what changes when only the queue enforces the list.

## 2. Add the configuration

Create `.github/merge-queue.toml`. One key has no default: the workflow
files, under `.github/workflows`, that produce the required checks.

```toml
[checks]
workflows = ["ci.yml"]
```

That is a complete configuration. Every other key has a default:
the base is `main`, the label is `ready-to-merge`, each pull request lands
as one squashed commit. If your default branch is not `main`, name it in
`base` under `[queue]`. [configuration.md](configuration.md) lists every
key, and [`examples/merge-queue.toml`](../examples/merge-queue.toml) is a
commented file to start from when you want more.

## 3. Add the workflow

The queue runs as a workflow in your repository. Copy the example and pin
it to the release it names:

```sh
mkdir -p .github/workflows
curl -fsSL https://raw.githubusercontent.com/kensac/merge-queue/main/examples/merge-queue.yml \
  -o .github/workflows/merge-queue.yml

# The release the example names, and that release's commit.
tag=$(sed -n 's/.*kensac\/merge-queue@<commit> # //p' .github/workflows/merge-queue.yml | head -n 1)
sha=$(gh api "repos/kensac/merge-queue/commits/$tag" --jq .sha)
sed -i.bak "s/@<commit>/@$sha/" .github/workflows/merge-queue.yml
rm .github/workflows/merge-queue.yml.bak
```

Then open `.github/workflows/merge-queue.yml` and make it name your CI. The
example assumes a CI workflow whose `name:` is `CI`; if yours is called
something else, change it in the two places the example has it:

```yaml
  workflow_run:
    workflows: [CI]          # the name: of each workflow in [checks] workflows
```

```yaml
         (github.event.workflow_run.name == 'CI' && github.event.workflow_run.event == 'pull_request'))) ||
```

If you changed `label`, `hotfix_label` or `batch_branch_prefix` in the
configuration, change them in the workflow's `if:` as well. The queue
checks that the two files agree before every run, and fails the run with
the line that disagrees when they do not.

On a private repository, also change the schedule from every five minutes
to hourly (`'0 * * * *'`): the comment above it in the example says why.

## 4. Check the wiring before you push

With Go installed, from the root of your checkout, at the release you
pinned:

```sh
GITHUB_WORKFLOW_REF=owner/repo/.github/workflows/merge-queue.yml@main \
  go run "github.com/kensac/merge-queue/v2/cmd/merge-queue@$tag" check-setup
```

It prints nothing when the two files agree and exits 0. Otherwise it prints
one line per problem, starting `Error:`, and
[troubleshooting.md](troubleshooting.md#the-check-the-setup-step-fails)
says what to do about each. Without Go, skip this: the action runs the same
check before every reconcile.

## 5. Let the queue's batches start CI (optional, recommended)

A batch is tested as a pull request into the base, and GitHub starts no
workflow for a pull request that a workflow's own token opens. So the queue
opens batch pull requests with a second token, which can do that and nothing
else:

1. Create a fine-grained personal access token (Settings, Developer
   settings, on your account) for this repository only, with the repository
   permission **Pull requests: Read and write** and no others.
2. Store it as the repository secret the example workflow reads:

   ```sh
   gh secret set MERGE_QUEUE_TOKEN
   ```

You can skip this for a first try. Without the token the queue builds each
batch and then waits, and the run's log says which pull request to open by
hand (step 8 shows the line).

## 6. Merge the two files

Commit `.github/merge-queue.toml` and `.github/workflows/merge-queue.yml`
and merge them into the base as you merge today. The queue cannot land this
one itself: it is not running yet, and its token may not push a change to
`.github/workflows` in any case.

**On a public repository**, GitHub may block the workflow's
`pull_request_target` trigger until an Actions policy allows it; its runs
then end in `startup_failure`. The queue still works from its schedule, a
few minutes behind. To allow the trigger, see
[troubleshooting.md](troubleshooting.md#a-labelled-pull-request-is-not-picked-up-for-minutes).

## 7. Run it once

```sh
gh workflow run merge-queue.yml
gh run watch   # choose the "Merge queue" run; try again if it is not listed yet
```

(Or: Actions, Merge queue, Run workflow.) The `reconcile` job's "Reconcile"
step ends with the queue's report. On its first run, with nothing queued,
it reads like this; the first two lines here are from this project's own
repository:

```text
Check requirements: coverage, dry-run, go-run, lint, other-systems (macos-latest), other-systems (windows-latest), release-files, test (scenario), test (unit)
Capacity: 1 batches (20 concurrent runner jobs / 14 jobs per batch (go.yml: 12 jobs in workflow run 51053985713; e2e.yml: 2 jobs in workflow run 51950676464))
Events: none
Actions:
  - create label ready-to-merge
  - create label ready-to-merge:hotfix
  - create label merge-queue:freeze
```

"Check requirements" is what the queue found in step 1: check that it is
the list you expect. "Capacity" is how many batches it will test at once,
and how it worked that out. The labels are the ones the queue reads; it
creates any that are missing.

If the run failed instead, its last lines say why:
[troubleshooting.md](troubleshooting.md) has each message.

## 8. Land a pull request

Open a pull request into the base, and when you would have merged it, label
it `ready-to-merge` or comment `/queue`:

```sh
gh pr edit 12 --add-label ready-to-merge
```

From here the queue tells you where the pull request stands in one comment
on it, which it rewrites as things change. The comments below are the
queue's own text, from its tests, where the repository is `o/r` and the
batch holds pull requests #3 and #9.

**Queued, waiting for its own CI.** The pull request's own required checks
have not passed yet on its head:

> **Merge queue:** Queued, position 3 of 3; this PR's own checks are waiting on: check.
>
> It joins a batch once its own required checks pass on its head.
>
> Pushing to this branch removes it from the queue. `/queue dequeue` or removing `ready-to-merge` takes it out.

**Queued, ready.** Its own checks passed; it is waiting for a batch:

> **Merge queue:** Queued, position 2 of 3.
>
> It joins the next batch when the queue has a free batch slot.
>
> Pushing to this branch removes it from the queue. `/queue dequeue` or removing `ready-to-merge` takes it out.

**In a batch.** The queue has built the branch `merge-queue/batch-4`: the
base, plus one squashed commit for each pull request in the batch. It opens
a pull request named "Merge queue batch 4" from that branch into the base,
and your CI runs on it:

> **Merge queue:** Testing in batch 4 (waiting on: check).
>
> Batch 4 on [`merge-queue/batch-4`](https://github.com/o/r/tree/merge-queue/batch-4): #3, #9. Testing commit `bbbbbbb` ([CI](https://ci/run/1)).
>
> When the required checks pass on that commit, main fast-forwards to it and this PR is closed with a link to its commit.
>
> Pushing to this branch removes it from the queue. `/queue dequeue` or removing `ready-to-merge` takes it out.

If you skipped the token in step 5, the batch waits here, and the run's
report has this line. Open the pull request it asks for, and CI starts:

```text
Waiting: merge-queue/batch-4 needs a batch pull request into the base to start its checks
```

```sh
gh pr create --base main --head merge-queue/batch-4 --title "Merge queue batch 4" --body ""
```

**Landed.** The required checks passed on the batch's commit, so the queue
moved the base to exactly that commit:

> **Merge queue:** landed on main as https://github.com/o/r/commit/dddddddddddddddddddddddddddddddddddddddd in batch 4 (with #3, #9).
>
> Closing this pull request: its change is on main as its own commit.

Your pull request is now **closed**, not merged, with that link to its
commit on the base; its branch is deleted if it was in this repository. The
batch's own pull request is the one GitHub shows as merged. To have GitHub
show each pull request as merged instead, set `landing = "merge"` under
`[queue]`, which keeps its commits under a merge commit.

The pull request's head also carries a `merge-queue` commit status all the
way through: pending while it is queued, success once it has landed, failure
if it left the queue.

## When it does not land

A pull request that leaves the queue is told why in the same comment, which
then starts:

> **Merge queue:** removed from the queue:

[troubleshooting.md](troubleshooting.md#the-status-comment-says-removed-from-the-queue)
lists every reason and what to do about it. Two are worth knowing on the
first day:

- **Pushing to a queued pull request takes it out.** What was queued is no
  longer what would land. Label it again when the new head is ready.
- **A batch that fails is not the end of the batch.** The queue retests its
  pull requests in halves until it finds the one that fails on its own,
  removes that one with a link to the failing check, and lands the rest.

## Commands

A comment that starts with one of these, from an owner, member or
collaborator of the repository (`[queue] command_associations`):

| comment | what it does |
|---|---|
| `/queue` | queues the pull request (adds the queue label) |
| `/queue hotfix` | queues it at the front (adds the hotfix label) |
| `/queue priority <level>` | queues it at a level of `[priority] levels`; `none` drops the level |
| `/queue dequeue` | takes it out of the queue (removes both labels) |
| `/queue status` | rewrites the status comment now |
| `/queue freeze` | on any issue or pull request: the queue goes on testing but lands nothing while it is open and carries the freeze label |
| `/queue unfreeze` | ends that freeze |

Labels are what the queue reads; a command only changes labels. So adding
or removing a label by hand does the same as its command.

## Where to go next

- [configuration.md](configuration.md): every key. The ones most
  repositories reach for first are `[batching] own_checks = "supersede"`,
  which stops a pull request's own CI and its batch's CI running one after
  the other, `[checks] retries` for flaky checks, and `[dashboard] issue =
  true` for one issue that shows the whole queue.
- [troubleshooting.md](troubleshooting.md): what to do when something is
  wrong, by symptom and by message.
- [design.md](design.md): how the queue works and why it is safe, in full.
- What the queue costs in Actions minutes, which the
  [README](../README.md) leads to: read it before turning the queue on for a
  busy private repository.
