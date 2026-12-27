# Troubleshooting

By symptom. Each entry quotes what the queue says, where it says it, and
what to do. In a quoted message, `...` stands for the part that varies: a
file, a label, a number.

The queue tells you what it is doing in three places:

- **The status comment** on each pull request it holds, which starts
  "Merge queue:". `/queue status` rewrites it now.
- **The run's log.** In the repository's Actions, open the latest "Merge
  queue" run, the `reconcile` job, the "Reconcile" step. It ends with a
  report: the required checks it found, its capacity, what happened
  ("Events"), a line starting `Waiting:`, `Error:` or `Warning:` for
  anything that may need a person, and what it wrote ("Actions").
- **The job summary** of the same run, which has the same report and a week
  of analytics.

To see what the queue would do without it writing anything, run a dry run:
dispatch the workflow with `dry_run` ticked, or, from a checkout of the
repository with `gh` signed in:

```sh
go run github.com/kensac/merge-queue/v2/cmd/merge-queue@latest run --dry-run
```

Contents:

- [A labelled pull request is not picked up for minutes](#a-labelled-pull-request-is-not-picked-up-for-minutes)
- [A labelled pull request is never picked up](#a-labelled-pull-request-is-never-picked-up)
- [The "Check the setup" step fails](#the-check-the-setup-step-fails)
- [The "Reconcile" step fails](#the-reconcile-step-fails)
- [The "Install the queue" step fails](#the-install-the-queue-step-fails)
- [A pull request stays queued and never joins a batch](#a-pull-request-stays-queued-and-never-joins-a-batch)
- [A batch never finishes testing](#a-batch-never-finishes-testing)
- [A batch passed and did not land](#a-batch-passed-and-did-not-land)
- [The status comment says "removed from the queue"](#the-status-comment-says-removed-from-the-queue)
- [A `/queue` comment does nothing](#a-queue-comment-does-nothing)
- [The dashboard's boxes do nothing](#the-dashboards-boxes-do-nothing)
- [Nothing ran on the base after a landing](#nothing-ran-on-the-base-after-a-landing)
- [A notification never arrives](#a-notification-never-arrives)
- [Reporting a bug](#reporting-a-bug)

## A labelled pull request is not picked up for minutes

The label is on, and the status comment only appears at the next scheduled
run. In Actions, the "Merge queue" runs started by the label end in
`startup_failure`.

GitHub blocks `pull_request_target` on public repositories unless an
Actions policy allows it. The queue still works without the trigger, from
its schedule and from CI finishing, a few minutes behind. To allow it for
the queue's workflow only: Settings, Actions, Policies, or with the API:

```sh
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

`allowed_events` is an allowlist: name every event the workflow triggers
on. Leave out `issues` and the dashboard's boxes do nothing.

## A labelled pull request is never picked up

No status comment appears, even after a scheduled run.

- **Did a run start?** Look for "Merge queue" runs in Actions. A scheduled
  workflow only runs from the default branch, so the workflow file must be
  merged there. To start a run now: `gh workflow run merge-queue.yml`.
- **Did the run skip the `reconcile` job?** The workflow's `if:` filters
  events by the label's name before a runner starts. If you renamed the
  label in the configuration and not in the workflow, labelling starts
  nothing. The action's "Check the setup" step catches this on the next
  run that does start; see the next section.
- **Is the label the configured one?** The queue reads `[queue] label`
  (`ready-to-merge` unless you changed it) and `[queue] hotfix_label`. Any
  other label is ignored.
- **Does the pull request target the base?** A pull request into another
  branch is only queued when that branch is the head of a queued pull
  request (a stack). Otherwise it is removed, and its status comment says
  so; see ["removed from the queue"](#the-status-comment-says-removed-from-the-queue).

## The "Check the setup" step fails

Before every reconcile the action checks that the configuration and the
calling workflow agree. It prints one line for each problem, starting
`Error:`, and fails the run. The same check runs on your machine or in your
CI: see step 4 of [getting-started.md](getting-started.md).

### The configuration is refused

These lines start with the configuration's path.

> ...reading the configuration...

The file is not there. The action reads `.github/merge-queue.toml` from the
checkout unless its `config` input names another path, and the example
workflow checks out the default branch: the file must be merged there.

> ...not valid TOML...

The rest of the line is the TOML parser's.

> ...unknown sections...

> ...unknown keys in...

A table or a key the queue does not have: usually a typo, or a key from a
newer release than the one your `uses:` line pins.
[configuration.md](configuration.md) lists the keys of the release it is
read at.

> ...[checks] workflows must name...

`[checks] workflows` is the one key without a default. Give it the file
names, under `.github/workflows`, of the workflows that produce the
required checks: `workflows = ["ci.yml"]`.

> ...needs ... saying why

A number that bounds the queue (`runner_concurrency`, `concurrent_batches`,
`max_batch_size`, `retries`, `pending_failure_depth`, `wait`) is refused
without `<key>_reason` beside it, a sentence saying why that number, so
that a limit is never picked and forgotten:

```toml
[checks]
workflows = ["ci.yml"]
retries = 1
retries_reason = "the browser tests fail about once in fifty runs"
```

> ...[checks] required lists the required checks, so sources and fallback, which read them from protection, do not apply: drop them

`required` replaces reading the checks from GitHub. Keep `required` and
remove `sources` and `fallback`, or the other way round.

> ...second_stage_workflows and second_stage_checks go together...

Set both or neither: the workflows the queue dispatches on a batch, and the
required checks those workflows report.

> ...names the environment variable holding the secret, not the secret itself...

A `[notify]` key holds a URL or a token. Put the secret in a repository
secret, pass it to the action's step in `env:`, and give the key the
variable's name: `slack = "MERGE_QUEUE_SLACK_URL"`.

Other lines name the table and key, and the values the key takes.

### The configuration and the workflows disagree

> ...does not exist

A workflow named in `[checks] workflows`, `after_land_dispatch` or
`second_stage_workflows` is not a file in `.github/workflows`. Give the
file's name (`ci.yml`), not the workflow's `name:`.

> ...has no workflow_dispatch...

The queue starts some workflows itself, by dispatch: the calling workflow
(a watching run hands over to a fresh one, and a `/queue` command starts a
reconcile), every workflow in `after_land_dispatch`, and every workflow in
`second_stage_workflows`. Add `workflow_dispatch:` under `on:` in the
workflow the line names.

> ...does not filter events by '...'

The calling workflow's `if:` must name the queue label, the hotfix label
and the batch branch prefix exactly as the configuration has them, each in
single quotes. Change the workflow to match the configuration. Without the
name, the events that carry it never start a reconcile.

> ...triggers on issue_comment and runs no step with `mode: command` to apply comment commands

A workflow that receives comments needs the `command` job of
[`examples/merge-queue.yml`](../examples/merge-queue.yml): comment commands
are applied in a job of their own, outside the queue's concurrency group,
so that a cancelled pending run never loses one.

> [dashboard] issue is on, and no workflow in ...

See [The dashboard's boxes do nothing](#the-dashboards-boxes-do-nothing).

## The "Reconcile" step fails

The log has a line holding `msg="reconcile failed"` and the error, and the
job summary has the same error after "Error:". If the report has a line
starting `Error: batch` instead, the queue could not build or push that
batch: the rest of the line is what git or GitHub answered, its pull requests
stay queued, and the next reconcile tries again.

> could not discover any check requirement

The queue found no required check on the base and refuses to land anything
judged against nothing. Either require status checks on the base (a ruleset
or branch protection), or, where the base cannot be protected, list them in
`[checks] required`. If the base is protected and the queue still finds
nothing, its log says which of `[checks] sources` it could read: `check
requirement source read` with what it found there, or `check requirement
source not readable with this token`.

> the pull-request-token was refused...

The token that opens batch pull requests was refused. The message goes on
to say which case it is:

> ...it is expired, revoked or mistyped...

> ...it cannot open pull requests here...

Batches built meanwhile wait, and get their pull requests on the first run
after the token works. To replace it: create a new fine-grained token for
this repository only, with Pull requests: Read and write and nothing else;
store it in the secret the workflow passes as `pull-request-token`
(`gh secret set MERGE_QUEUE_TOKEN`); dispatch the workflow and check that
the run succeeds; then revoke the old token.

> the state changed under this reconcile, leaving it to the next

A warning, not a failure. Another run saved the state first, so this one
gave way and the next reconcile carries on from what was saved. Runs in the
`merge-queue` concurrency group never overlap: if you see this often, check
that the `reconcile` job still has the example's `concurrency:` block.

> comment commands are applied by `command` in a job outside the queue's concurrency group; this invocation only reconciles

A warning. The `reconcile` job ran for a comment. Copy the example
workflow's `if:` for that job, which leaves comments to the `command` job.

### Running it on your own machine

> no token: set GITHUB_TOKEN, or sign in with `gh auth login`

> no repository: set GITHUB_REPOSITORY, or run inside a checkout `gh` knows

Off Actions the queue takes both from `gh`. Sign in, and run it from the
root of a checkout of the repository the queue merges for.

> --assume-labelled only makes sense with --dry-run

`--assume-labelled 12,15` plans as if those pull requests were labelled; it
is refused on a run that would write.

## The "Install the queue" step fails

> ...has SHA-256 ..., but release/checksums.txt at this commit says ...

The release binary the action downloaded is not the one whose checksum is
committed at the commit you pinned, so it was deleted and not run. Run the
job again in case the download was damaged. If it happens twice, do not
work around it: report it through [SECURITY.md](../SECURITY.md).

A line ending `; building from source` is not a failure. The action is
pinned to a commit that is not a release's (a branch, or a commit after a
release), or could not download the binary, and builds the queue with Go
instead, which takes about a minute longer.

> ...use reconcile or command

The action's `mode` input is neither.

## A pull request stays queued and never joins a batch

Read its status comment.

> It joins a batch once its own required checks pass on its head.

The line above it names the checks it is waiting on. The pull request joins
a batch once they have passed on its own head. If its CI has finished and a check is
still named, the required check's name on the base matches no job. Compare
the name with the checks listed at the bottom of the pull request: a renamed
job needs the rule (or `[checks] required`) renamed too.

To batch pull requests without waiting for their own CI at all, set
`[batching] own_checks = "concurrent"` or `"supersede"`.

> It joins the next batch when the queue has a free batch slot.

It is ready, and every batch slot is taken. The log's `Capacity:` line says
how many batches the queue tests at once and how it worked that out:
`[capacity] runner_concurrency` over the jobs one batch's workflows run.
Raise `runner_concurrency` if your plan runs more jobs at once, or set
`concurrent_batches`.

If the log's Events say the pull request was `held ... for more entries`,
`[batching] wait` is holding the batch open for more pull requests, as
configured.

## A batch never finishes testing

The status comment says "Testing in batch N" and nothing changes.

> Waiting: ... needs a batch pull request into the base to start its checks

The run's log has this line. The batch's branch is pushed and nothing has
started CI on it, because the queue has no token that can open its pull
request (a pull request the workflow's own token opens starts no workflow).
Open it yourself, and CI starts:

```sh
gh pr create --base main --head merge-queue/batch-N --title "Merge queue batch N" --body ""
```

To stop doing that by hand, add the `MERGE_QUEUE_TOKEN` secret: step 5 of
[getting-started.md](getting-started.md).

> ...waiting on: ...

The batch's pull request exists and a required check named there has not
reported on it.

- **CI did not run on the batch's pull request.** The workflows in
  `[checks] workflows` must trigger on `pull_request` for pull requests
  into the base, including from branches starting `merge-queue/batch-`. A
  `branches:` or `paths:` filter that excludes the batch leaves the check
  unreported for ever.
- **CI ran, and no job has that name.** As above: the required check's name
  must be a check your CI reports.
- **CI passed, and nothing has reconciled since.** A batch lands at the
  next reconcile after its checks pass: at once when a run is watching it
  (the action's `watch-minutes`), otherwise when the calling workflow's
  `workflow_run` trigger fires, which needs it to name your CI workflow's
  `name:`, and failing both at the next scheduled run.

## A batch passed and did not land

> The queue is frozen by ...: it lands nothing until each is unfrozen (`/queue unfreeze` there) or closed.

The status comment says so. An open issue or pull request carries the
freeze label (`merge-queue:freeze`). The queue goes on testing, and lands
what passed as soon as the last freeze ends: comment `/queue unfreeze` on
each issue named, remove its label, or close it.

> landing was refused

A warning in the log, with GitHub's answer, and `Warning: landing batch
...` in the report. The base's rules refused the fast-forward. The batch
stays, and every reconcile tries again, so a rule that is satisfied later
(commonly a pull request's own required checks finishing) lands it then.
A rule the workflow's token can never satisfy stops every landing: GitHub's
answer, in the warning, says what it refused.

## The status comment says "removed from the queue"

> **Merge queue:** removed from the queue: ...

The sentence after the colon is the reason. A pull request the queue
removed loses its queue label, so that queueing it again is always
deliberate: once the cause is dealt with, label it again or comment
`/queue`.

| the reason starts | what happened | what to do |
|---|---|---|
| `the queue label was removed` | Someone removed the label, or commented `/queue dequeue`. | Nothing. Label it again to requeue. |
| `the pull request was closed` | It was closed while queued. Its label stays on. | Reopen it and it is queued again. |
| `new commits were pushed after it was queued` | An entry is pinned to the head it had when it was queued; a push means that is no longer what would land. The comment gives both commits. | Label it again when the new head is ready. |
| `it is a draft` | A draft cannot be queued. | Mark it ready for review, then label it again. |
| `it does not target the queue's base branch` | It targets a branch other than `[queue] base`, and that branch is not the head of a queued pull request. The comment says which. | Point it at the base, or queue the pull request it is stacked on first; then label it again. |
| `the pull request it is stacked on left the queue` | It was queued behind another pull request, which was removed. | Requeue that one, then label this one again. |
| `a required check failed on the pull request's own head` | Its own CI failed. The comment names the failing check, with a link. | Push a fix, or rerun the check if it is flaky; then label it again. |
| `its title or body failed an admission rule` | The title or body matches one of `[admission] reject_patterns`. They become the commit message on the base. | Edit the title or body, then label it again. |
| `it does not apply cleanly` | It conflicts with the base, or with a pull request ahead of it in its batch. | Rebase it onto the base (after the ones ahead have landed, if the conflict is with them), then label it again. |
| `it changes .github/workflows` | The workflow's token may not push a change to a workflow, so the queue can never land this one. | Merge it yourself. |
| `it has no changes left` | Everything it changes is already on the base, or in the pull requests ahead of it. | Close it if its change has landed. Otherwise push the change, then label it again. |
| `its batch failed and it failed again when tested on its own` | The batch's CI failed, the queue retested its pull requests in halves, and this one failed alone. The comment links the failing check. | Push a fix, then label it again. If the failure was a flake, label it again as it is; `[checks] retries` reruns failed checks before the queue blames anyone. |

A pull request that was in a failed batch and is **not** removed needs
nothing from you: the queue goes on testing it in a smaller batch.

## A `/queue` comment does nothing

- **The comment must start with `/queue`.** The workflow starts no job for
  any other comment, and the queue reads only the comment's first line.
- **Editing a comment into a command does nothing.** The workflow triggers
  on comments being created.
- **The author is not obeyed.** Only authors whose association with the
  repository is in `[queue] command_associations` are: owners, members and
  collaborators unless you changed it. The `command` job's log says when it
  ignored a comment for this.
- **The workflow has no `command` job.** See the `mode: command` message in
  [The "Check the setup" step fails](#the-check-the-setup-step-fails).

The queue answers a command it cannot apply with a comment:

> Unknown queue command ...

The commands are `/queue`, `/queue hotfix`, `/queue priority <level>`,
`/queue dequeue`, `/queue status`, `/queue freeze` and `/queue unfreeze`.

> Unknown priority ...

> `/queue priority` needs a level...

The levels are the names in `[priority] levels`, and `none` to drop the
level. With no `[priority] levels` configured there are no levels to name.

## The dashboard's boxes do nothing

Ticking a box edits the dashboard issue, and a workflow has to act on that
edit.

> [dashboard] issue is on, and no workflow in ...

"Check the setup" fails with this when no workflow triggers on
`issues: types: [edited]` and runs a step with `mode: command`. Copy both
from [`examples/merge-queue.yml`](../examples/merge-queue.yml): the
`issues` trigger, and the `command` job with its `if:`.

> ...filters them by an issue label other than...

The workflow's `if:` names a dashboard label other than `[dashboard] label`.
Make the two the same.

If the check passes and boxes still do nothing:

- an Actions policy with an `allowed_events` list that leaves out `issues`
  blocks the edit's run. Add it;
- the person ticking has no write access to the repository. Only people who
  can write are obeyed.

## Nothing ran on the base after a landing

A deploy or a build that runs on a push to the base did not run after the
queue landed a batch. A fast-forward made with the workflow's token starts
no workflow. Name the workflows that must run in `[checks]
after_land_dispatch`, and give each a `workflow_dispatch` trigger: the queue
dispatches them on the base after every landing.

## A notification never arrives

A failed delivery is a warning in the run, never a failed reconcile. The
log says `notifying failed`, with one of:

> ...is not set in the action step's environment

The configuration names an environment variable the action's step does not
set. Pass the secret in the step's `env:`, from a repository secret.

> ...does not hold a URL

The variable is set, and its value is not a URL: check the secret.

> sending to ...

The destination refused the message or could not be reached; the rest of
the line is its answer.

## Reporting a bug

If the queue did something this page does not explain, open a
[bug report](https://github.com/kensac/merge-queue/issues/new/choose) with
the three things it decides from: your `.github/merge-queue.toml`, the
"Reconcile" step's log from the run that went wrong, and the status comment
as it read then.
