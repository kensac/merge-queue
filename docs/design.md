# Design

This document defines the merge queue's domain: each concept once, with the
one word used for it everywhere (code, logs, status comments, configuration
and README). If a word here and a word in the code disagree, the code is
wrong.

## The model at a glance

```mermaid
flowchart LR
    PR[Pull request] -- queue label --> E[Entry<br/>queued]
    E -- ready,<br/>capacity free --> B[Batch<br/>building]
    B -- batch branch pushed,<br/>batch pull request opened --> T[Batch<br/>testing]
    T -- every CheckRequirement passed --> L[Landing:<br/>base fast-forwards<br/>to the candidate commit]
    T -- a CheckRequirement failed --> S[Bisection:<br/>entries requeued<br/>with a size limit]
    S --> E
    T -- an entry departs, or<br/>the base moves --> X[Batch abandoned:<br/>entries requeued]
    X --> E
    E -- label removed, closed,<br/>new push --> W[Withdrawal]
    E -- own checks failed,<br/>conflict, failed alone --> V[Eviction]
```

## Glossary

### Where things happen

**Repository.** The GitHub repository the queue lands pull requests into.

**Base branch.** The branch the queue lands on (`[queue] base`, usually
`main`). Its newest commit is the **base head**.

**Pull request.** GitHub's pull request, identified by its
`PullRequestNumber`. Its newest commit is its **head commit**, on its **head
branch**.

**Queue.** Everything the queue holds for one base branch: its entries and
its batches. There is one queue per configuration.

### What is queued

**Queue label.** The label that asks for a pull request to be queued
(`[queue] label`). The **hotfix label** (`[queue] hotfix_label`) asks the
same at a higher priority. Labels are the single source of truth for what
someone asked for: comment commands only change labels.

**Entry.** A pull request in the queue. It is pinned to its **queued head**,
the head commit it had when it entered. If the pull request's head commit
changes, the entry is withdrawn: what was approved is no longer what would
land.

**Priority.** An integer ordering entries: higher first, then first queued
first. It comes from the pull request's labels, read afresh every reconcile:
a **priority level** (`[priority] levels`, names to integers from -100 to 100)
is its label, `label_prefix` plus the name, such as `priority:high`; with
several the highest counts, and with none it is 0. A level only orders.
Labels are matched as GitHub matches them, without regard to case.

**Urgent.** An entry with the hotfix label, whose priority (1000) is above
every level. Only an urgent entry is never held for more entries and, with
`[queue] hotfix_preempts`, preempts batches carrying none.

**Stack.** A chain of pull requests, each targeting the head branch of the
one below (in this repository). A **stacked entry** is queued only while the
one below is queued, or after it landed; it is never ready before the one
below is batched or ahead of it, so a stack is batched and lands in order,
whatever the priorities. Its change is what its head adds to the head it was
stacked on (`stacked_on_head`), so under the squash landing it applies after
the one below landed squashed. When an entry lands, the pull requests the
queue knows are stacked on it are **retargeted** at the base; one it does not
know keeps its base branch (which is then not deleted) until it is queued,
when it is retargeted and the branch deleted. If the one below leaves the
queue, the entries stacked on it are withdrawn with it. **Landed** keeps the
last 100 entries to land, and their heads, for this.

**Own checks.** The required checks on a pull request's own head (its
pull request workflow runs), judged like a batch's but without the second
stage. They never decide a landing, which only a candidate's verdict does
(invariant 1); they decide when an entry is **ready** to be batched, as
`[batching] own_checks` says:

- `await` (the default): once its own checks passed.
- `concurrent`: unless they failed, so a pull request labelled as soon as it
  is pushed is tested in a batch alongside its own CI rather than after it.
  Own checks that then fail evict it, abandoning its batch.
- `supersede`: as `concurrent`, and once the entry is in a batch the queue
  cancels its own runs of `[checks] workflows` still going on its queued
  head (**superseding** them): the batch tests what would land, on top of
  the base as it is now, and on a runner-bound plan its own runs would only
  hold the runners the batch's CI waits for. A batch that fails is bisected
  as ever, so a broken pull request is found by its batches instead. Its
  own checks on that head are ignored from then on (`if: always()` jobs
  still run in a cancelled workflow run, and fail), until a push makes a
  new head and withdraws the entry.

Readiness is a matter of cost, never of correctness: batching before the own
checks passed risks a batch failing for one entry's sake, which bisection
already bounds. The queue label is what authorises the queue to test a pull
request's change in a batch, whatever its own checks say.

**Size limit.** The largest batch an entry may be tested in. Bisection sets
it; it is otherwise unlimited (or `[capacity] max_batch_size`).

### How entries are tested

**Batch.** Entries tested together, identified by a `BatchID`. A batch is
built on a **batch base** (the base head, or the candidate commit of the
batch before it), as one **entry commit** per entry, in order. Its last
commit is the batch's **candidate commit**: the commit the base branch
fast-forwards to if the batch passes. Batches **overlap**: each candidate
holds every batch before it, so a later batch that passed has tested the
earlier ones' changes too. **Landing through** a batch lands it and every
batch before it in one fast-forward to its candidate, which passed. With
`[checks] optimistic` the queue lands through a passed batch while batches
before it are still testing; with `[checks] pending_failure_depth = N` a
failed batch (past its retries) waits for up to N batches behind it, and is
landed through the first of them that passes, its failure recorded as a
flake, before it is bisected.

**Batch branch.** The branch holding a batch's commits
(`[queue] batch_branch_prefix` and the BatchID, e.g. `merge-queue/batch-7`).

**Batch pull request.** The pull request from a batch branch into the base
branch, titled "Merge queue batch N". Its CI judges the candidate commit:
branch protection counts checks only from pull request workflow runs.

**Speculative batch.** A batch built on another batch's candidate commit,
tested while that batch is still testing. Landing the first moves the base
head to exactly the second's batch base, so the second can land right after.

**Composition.** Which ready entries the next batch is formed from, and
why: every batch records a sentence saying why it holds what it holds ("the
first 2 ready entries: max_batch_size is 2", "#7 alone: it carries
merge-queue:isolate"), shown in its formed event and its batch pull request.
In order:

- An **isolated entry** (`[batching] isolate_label`, or a changed file
  matching `[batching] isolate_paths`, where `**` spans directories) is tested
  in a batch of its own, and no batch reaches past it.
- The formation chooses within the **size limit**: `[capacity]
  max_batch_size`, tightened by the **adaptive size** when `[batching]
  adaptive` is on, and by an entry's own limit after a failed batch
  (bisection). The adaptive size halves after a failed batch and grows by one
  after each landing, until max_batch_size bounds instead.
- A batch that could still grow is **held** until its oldest entry has
  waited `[batching] wait`, so later entries share its CI run. A hotfix is
  never held.

**Lane.** The set of `[lanes]` a pull request is in: those whose `paths`
globs one of its changed files matches, or what `[lanes] command` prints
for it (run with sh in the workflow's checkout of the base, never pull
request code, with the changed files on standard input). A pull request in
none is in no lane; one in several is in the lane of that set. A batch only
holds one lane's entries, so a failure bisects only that lane's pull
requests and a waiting lane (`[batching] wait`) does not hold another. The
base still only fast-forwards, so batches of different lanes still chain:
lanes keep failures apart, they do not land out of order. The files are those
GitHub lists for the pull request. Once the one below in its stack lands as a
squash, that list has the landed one's files too, until the pull request is
rebased: it may then be in more lanes than its own change is, or be tested
alone for a path it does not change.

**Capacity.** How many batches may be testing at once. Measured each
reconcile from `[capacity] runner_concurrency` and the jobs one batch's CI
takes, unless `[capacity] concurrent_batches` sets it.

**Entry commit.** The commit one entry becomes in a batch, as the
**landing style** (`[queue] landing`) says:

- `squash` (the default): the change of its pull request squashed onto the
  batch so far, authored by the author of its head commit, with its title
  and number as the subject and its body as the message. The queue closes the
  pull request once it lands, with a link to the entry commit.
- `merge`: a merge commit of the pull request's head into the batch so far,
  "Merge pull request #N from <branch>" with the title as its message. The
  pull request's own commits land with it, so once the base holds its head
  GitHub shows the pull request as merged; the queue does not close it.

Either way an entry that conflicts, changes workflows without a token that
may push them, or adds nothing is left out of the batch and evicted.
An entry stacked on one left out is withdrawn with it; if its own change
applied all the same, the build forms no batch, since its candidate commit
would hold a change that is no entry's, and the entries still queued are
built again without it.

**Attempt.** One CI run of a batch's candidate commit. A rerun of the batch's
workflow runs is a new attempt of the same batch; a rebuilt batch is a new
batch. The queue starts one when a required check was cancelled, and with
`[checks] retries` when one failed (a **retry**, at most that many a batch,
only for checks that ran on Actions), before it bisects or evicts. Either
waits until the workflow runs to rerun have completed, as GitHub refuses
to rerun one still going; a workflow run going after the queue asked for
its rerun is that rerun, whose checks GitHub has not shown yet. A cancelled
attempt is only rerun for the first batch: a cancelled batch behind it waits
to be first, since what cancels checks is most often a concurrency group
shared with the batch ahead, where a rerun would cancel that one in turn.
Under `[checks] pending_failure_depth` it counts as failed meanwhile.

**Second stage.** Required checks that only run on a batch once every other
required check passed on it (`[checks] second_stage_checks`), from
workflows the queue dispatches on the batch branch then
(`second_stage_workflows`, each with a `workflow_dispatch` trigger and not
run on the batch pull request). A batch the first stage fails never spends
the second; a pull request's own head is judged without it.

**Flake.** A required check that failed on a batch's candidate and passed
when the queue retried it, recorded with the batch and its entries when the
batch lands. The state keeps the last 200, and past those every flake of
the week the analytics sum up (at most 400).

### How a commit is judged

**Check.** One check run or commit status that GitHub reports on a commit,
with a name, a state (passed, pending, failed or cancelled) and a link. A
rerun produces a newer check of the same name, which replaces the older one.

**CheckRequirement.** A check the base branch requires: a name, and the app
that must report it when protection says so. Read each reconcile from branch
protection and rulesets (`[checks] sources`), or, for a repository without
protection, listed in `[checks] required`; never empty.

**Verdict.** What a commit's checks add up to against the
CheckRequirements: **passed** (every requirement's newest check passed),
**failed** (one failed), or **pending** (any missing, running or cancelled).
A commit nobody has tested is pending, never passed.

### How entries leave

**Landing.** Fast-forwarding the base branch to a passed batch's candidate
commit. Every entry in the batch lands at once.

**Withdrawal.** An entry leaving because its pull request changed: its queue
label was removed, it was closed, a new commit was pushed, it became a draft,
or it was retargeted. Each has a `WithdrawalReason`.

**Eviction.** An entry removed by the queue: its own checks failed, it broke
an admission rule, it conflicts, it changes `.github/workflows`, it has no
changes left, or it failed alone. Each has an `EvictionReason`. An evicted
pull request loses its queue labels; to try again, fix it and label it again.

**Bisection.** What follows a failed batch, past its retries: the batch is
abandoned and each of its entries gets a size limit of half the batch, so
they are retested in halves until a failing entry is tested alone and
evicted (`failed alone`). It **fails fast**: a failed batch of several
entries behind the first is bisected at once, with the batches built on it,
rather than when it reaches the front. A single entry behind the first waits
to be first before it is evicted, since a batch ahead of it may be what
failed it.

**Abandoned batch.** A batch given up before it could land: an entry departed,
the base branch moved outside the queue, the batch before it was abandoned or
failed, or a hotfix preempted it. Its entries stay queued and its branch is
deleted.

**Freeze.** An open issue or pull request carrying the freeze label
(`[queue] freeze_label`, `merge-queue:freeze`), put there by hand or with
`/queue freeze` on it: while there is one, the queue lands nothing, and each
queued pull request's status comment names the issue. Batches keep forming
and testing, so what passed lands as soon as the last freeze ends:
`/queue unfreeze` on the issue (or removing its label), or closing it. The
issue is the record of who froze the queue and why.

**Notification.** A message to a `[notify]` destination about what a
reconcile did: landings, evictions, flakes, and the queue freezing and
unfreezing (the state keeps the issues freezing it, `State.Frozen`, so each
is told once). Sent once the state is saved, so a reconcile that lost the
race for the state tells no one; best effort, so a failure is a warning.

**History.** How the most recent entries left the queue (`State.History`:
the last 500, and past those every exit of the 14 days the dashboard charts,
at most 1000): landed (with the batch and its size), evicted (with the
reason) or withdrawn, with when each was queued and left. Analytics sum up
a week of it with the flakes; they go in every job summary and, with
`[dashboard] issue`, in the dashboard issue: the newest open issue with
`[dashboard] label` whose body carries `<!-- merge-queue-dashboard -->`, as
the queue wrote it; with none, the queue opens one. The queue rewrites it at once
when anything but its times changed, and at most every five minutes when
only those did (elapsed, waiting, ETAs), so a watched batch does not edit
the issue every reconcile.

**Dashboard boxes.** Each box carries a hidden marker,
`<!-- mq:action=requeue pr=9 -->`. Ticking one is an edit of the issue, an
`issues` event the command job handles outside the concurrency group, like a
`/queue` comment: the editor's permission must be write, maintain or admin
(an edit has no author association), each box becomes the label change its
comment command would make (freeze labels the dashboard issue; unfreeze
takes the label off every freezing issue), and a reconcile is dispatched.
The body is then read again and written with every box unticked, whoever
ticked them; edits the workflow token makes start no workflow.

### What a reconcile works with

**Reconcile.** One invocation of the queue: read a snapshot, plan, execute.
"Reconcile" always means this; a GitHub Actions run is a **workflow run**,
and a check run is a **check**.

**State.** What the queue persists between reconciles: entries, batches and
the next BatchID. One JSON file on the **state branch**
(`[queue] state_branch`), written last in each reconcile that changed it, by
compare-and-swap on its blob, so two reconciles that read the same state
cannot both write.

**Snapshot.** What one reconcile reads from GitHub: the pull requests the
state names or that carry a queue label (with their changed files and
command lanes when isolation or lanes need them), the freezes, the base
head, the CheckRequirements, each batch's verdict, which workflow runs of
the batches' failed and cancelled checks are still going, which batch pull
requests exist, and the capacity. Never persisted.

**Plan.** What a reconcile decides from a state and a snapshot: an ordered
list of actions and the next state. The core that makes it is pure.

**Action.** One write to GitHub or git: build a batch and push its branch,
open a batch pull request, fast-forward the base branch, delete a branch,
write a status comment, set a commit status, remove labels, close a pull
request, retarget a stacked pull request, turn off auto-merge, rerun a
workflow run's failed jobs, cancel an entry's superseded own checks, create
a queue label, write the dashboard issue, dispatch a workflow.

**Status comment.** The one comment the queue keeps on each pull request it
holds, marked `<!-- merge-queue-status -->`: position, batch, CI link, or why
the entry left and what to do next for that reason, naming the base branch
and the queue label. Rewritten only when its text changes.

**Commit status.** The `merge-queue` commit status the queue sets on each
entry's queued head: pending while queued, success when landed, failure when
it departs.

**Watch.** A reconcile that, while batches are testing, polls every
batch's verdict every five seconds and reconciles again when one changes,
and otherwise every five minutes, for up to `watch-minutes`, then **hands
over** to a fresh reconcile by dispatching its own workflow. A batch whose
verdict stays where the last reconcile left it waits those five minutes, not
one poll: one that passed but is frozen or behind a batch still testing, one
whose landing protection refused (commonly until the pull requests' own
checks pass), and one that failed but is held by `pending_failure_depth`.
Every batch is polled because a later one's verdict can be what the queue
acts on: with `optimistic` it lands through a later batch that passed, and
it bisects a later batch that failed. Polls ask by ETag, so GitHub answers
an unchanged verdict with a 304 that costs nothing against the rate limit;
with less than a quarter of the limit left they slow to every thirty
seconds.

## Lifecycles

### Entry

```mermaid
stateDiagram-v2
    [*] --> queued: queue label, eligible
    queued --> batched: chosen for a batch
    batched --> testing: batch pushed
    testing --> landed: landing
    batched --> queued: batch abandoned
    testing --> queued: batch abandoned, or bisection
    queued --> withdrawn
    batched --> withdrawn
    testing --> withdrawn
    queued --> evicted
    batched --> evicted: conflict, workflow change, no changes
    testing --> evicted: failed alone
    landed --> [*]
    withdrawn --> [*]
    evicted --> [*]
```

Only `queued`, `batched` and `testing` entries are in the state; which of the
three an entry is in follows from whether a batch holds it. A pull request
that carries the queue label but is ineligible on arrival (a draft, the wrong
base, failing own checks, an admission rule) is evicted without ever being
queued.

### Batch

```mermaid
stateDiagram-v2
    [*] --> building: entries chosen
    building --> testing: batch branch pushed
    building --> [*]: no entry applied, or one applied that was withdrawn
    testing --> passed: verdict passed
    testing --> failed: verdict failed
    testing --> testing: an attempt was cancelled, rerun
    passed --> landing: first in its chain
    landing --> landed: base fast-forwarded
    landing --> passed: protection refused; retried next reconcile
    failed --> bisecting: first in its chain
    bisecting --> [*]: entries requeued with a size limit
    testing --> abandoned
    passed --> abandoned
    abandoned --> [*]: entries requeued
    landed --> [*]
```

A batch is in the state from `testing` until it lands, is bisected or is
abandoned. `building` happens inside one reconcile; a batch whose push
failed is never recorded, and its branch is deleted as an orphan by the next
reconcile. A new batch never takes the number of a branch that exists: a push
over it would put commits on a pull request already open, and GitHub holds
the checks of commits the workflow token pushes to one until they are
approved.

A speculative batch of one entry that fails waits for the batches before it:
if one of them fails first, it is abandoned with them and rebuilt. One of
several is bisected at once (failing fast), unless a batch within the
pending-failure depth behind it may still pass.

## Invariants

1. **The base branch only fast-forwards, and only to a candidate commit
   whose verdict passed.** Branch protection enforces it on GitHub (the queue
   lands with the workflow token, which cannot bypass protection); the queue
   checks the verdict itself before it asks.
2. **An entry lands at most once, and only at its queued head.**
3. **Batches form a chain.** The first batch's batch base is the base head,
   and each later batch's is the candidate commit of the batch before it. A
   batch whose batch base is no longer that is abandoned.
4. **An entry is in at most one batch.**
5. **Every departure has a reason,** a `WithdrawalReason` or an
   `EvictionReason`, shown in the pull request's status comment.
6. **A reconcile can stop after any action.** Every action is idempotent and
   the state is written last, by compare-and-swap: the next reconcile finds
   orphan batch branches and deletes them, finds a landing the state does not
   record and completes it, and finds status comments by their marker rather
   than duplicating them. The landing is completed before anything is
   withdrawn: its pull requests may already be unlabelled, closed or merged,
   and landed all the same.
7. **The queue never runs a pull request's code.** It merges commits with git
   in a throwaway worktree and pushes the result.
8. **An empty set of CheckRequirements is an error, never a pass.**
9. **A stack lands in order:** no pull request lands before the one it is
   stacked on, and no batch tests it ahead of that one.
10. **An entry to isolate is never in a batch with another.**
11. **Lanes never share a batch.**

## Structure

```mermaid
flowchart TB
    CLI[cli: flags, environment] --> EX[executor]
    EX -- State + Snapshot --> CORE[domain: pure core]
    CORE -- Plan: actions + next state --> EX
    EX --> GH[(GitHub port)]
    EX --> GIT[(Git port)]
    EX --> ST[(Store port)]
    EX --> CLK[(Clock port)]
    EX --> LN[(Lanes port)]
    EX --> NT[(Notifier port)]
    GH -.implemented by.-> GHA[githubapi: REST and GraphQL]
    GIT -.implemented by.-> GR[gitrepo: worktree builds]
    ST -.implemented by.-> SS[statestore: state branch]
    LN -.implemented by.-> LC[lanecommand: the lanes command]
    NT -.implemented by.-> NF[notify: webhooks and ntfy]
```

- **`internal/domain`** is the pure core: the types above, the verdict, the
  policies (ordering and formation), the status comment text, and the
  planner. It takes a State and a Snapshot and returns Plans. It does no
  I/O.
- **`internal/executor`** runs a reconcile: reads the Snapshot through the
  GitHub port, asks the domain for a Plan, and applies each Action through
  the ports. Two decisions depend on what an action did, and are made in
  steps: building a batch (git decides which entries apply) and landing
  (protection may refuse).
- **Adapters** implement the ports: `internal/githubapi` (REST and GraphQL
  over `net/http`), `internal/gitrepo` (batch builds in a throwaway
  worktree), `internal/statestore` (the state file on the state branch, with
  compare-and-swap), `internal/lanecommand` (runs `[lanes] command` for a
  pull request's lanes), `internal/notify` (sends `[notify]`'s messages once
  the state is saved).
- **`internal/cli`** is the command line: it reads flags and the Actions
  environment, wires the adapters to the executor, and runs the watch.
- **`internal/config`** reads `.github/merge-queue.toml`;
  **`internal/commands`** parses comment commands into label changes;
  **`internal/setupcheck`** checks the calling repository's wiring, and writes
  it for a new one from `examples/`, which the binary embeds.
- **`internal/fakegithub`** is a fake GitHub served over HTTP, with refs and
  commits in a real bare git repository. Tests run the real adapters against
  it, so what is tested is what runs. **`internal/testutil`** builds the
  real git repositories tests use; **`internal/modulefiles`** holds the test
  that the module proxy can serve every file in the repository.

### A reconcile, step by step

1. Read the State and the Snapshot, the Snapshot's independent reads at
   once.
2. **Admit and withdraw:** reconcile entries with what the pull requests now
   say. Enqueue newly labelled ones, withdraw or evict the ones that changed,
   abandon any batch a departing entry was in.
3. **Advance:** walk each chain of batches from the front. Land a passed
   first batch (a step: the executor fast-forwards the base and reports
   whether protection allowed it), bisect a failed one, rerun a cancelled
   attempt, abandon a chain whose batch base the base head moved away from.
4. **Form batches:** while there is capacity and an entry is ready, choose
   the next batch (a step: the executor builds it with git, pushes it and
   reports which entries applied). With `own_checks = "supersede"`, cancel
   the superseded own checks of its entries, before its pull request opens
   and its CI asks for runners.
5. **Report:** write each status comment and commit status whose text
   changed, open missing batch pull requests, turn off auto-merge on queued
   pull requests, delete orphan batch branches.
6. Write the State.

## How the invariants are tested

- **Golden plans** (`internal/domain/plan_test.go`,
  `internal/domain/testdata/plans/`): each scenario sets up a State and a
  Snapshot, plans one reconcile with scripted outcomes for its two steps, and
  compares the events, actions and next state with a golden transcript. They
  are the planner's specification; `go test ./internal/domain -update`
  rewrites them for review.
- **Scenarios** (`internal/executor/scenario_test.go`): the real executor and
  adapters against `internal/fakegithub` and real git, one story each. After
  every reconcile, `invariants()` in `harness_test.go` checks invariants 1
  to 5: every move of the base was a fast-forward to a commit whose required
  check passed (the fake records each landing), and the queue asked for no
  other (the fake, like protection, refuses a non-fast-forward and a commit
  whose required checks have not passed, and the queue takes a refusal for a
  rule it cannot see, so only its requests show a landing asked for too
  early); no pull request's commit is on the base twice, and each is the
  change of the head its pull request has; the saved batches chain from the
  base head, each holding only queued entries and no entry twice; and every
  departed pull request's status comment gives a known reason.
  `TestAPassedBatchDoesNotLandOnceOneOfItsPullRequestsWasPushedTo` is
  invariant 2's other half: a candidate that passed does not land once it
  holds a head its pull request no longer has.
- **Randomised histories** (`internal/executor/property_test.go`): seeded
  sequences of opening, queueing, breaking CI, conflicting, changing
  workflows, pushing, unlabelling, labelling again, making a draft, closing,
  moving the base, cancelling CI, and freezing and unfreezing the queue. The
  invariants are checked after every reconcile, as is that nothing landed
  while the queue was frozen, and at the end every queued pull request
  either landed (and never one that breaks CI) or says why it left. Every change runs six fixed seeds on Linux; a nightly job (`long.yml`)
  runs a hundred more from a different first seed each night.
- **Randomised plans** (`internal/domain/property_test.go`): the planner
  alone, against a model of GitHub and git in memory, so every change runs
  400 histories in a few seconds. Each plan and each state is
  checked: a landing is asked for only through a whole chain to a candidate
  that passed, of entries at the heads their pull requests have (1, 2); the
  saved batches chain, within the capacity and the size limit (3, 4); an
  entry leaves the state landed or with a known reason, never both (5);
  reconciles stop at any action after a landing and the next completes it
  (6); stacks, isolation and lanes hold (9, 10, 11); and the queue settles
  with every stack landed in order and nothing that breaks CI landed.
- **Stopping after any write** (`TestTheQueueRecoversFromAReconcileStoppingAfterAnyWrite`,
  and its twin under the merge landing): the reconcile swept is the one
  that lands a batch, tells and closes its pull requests, deletes their
  branches and forms the next batch (the test fails if it stops doing all
  of that). The fake fails every request after the k-th write, for every k
  that reconcile makes, and again applies the k-th write but answers it 502,
  as when GitHub's answer is lost; the next reconciles land everything
  exactly once, leave no batch branch behind, no pull request with two
  status comments, and no landed pull request open or told it was removed
  (invariant 6). So after a 5xx or a lost answer the client sends a POST
  again only when repeating it cannot double what it made, and a landing
  the state does not record is completed before its pull requests, closed
  or merged by then, are asked whether they are still queued.
  `TestTheQueueRecoversFromAReconcileStoppingAfterEachKindOfWrite`
  (`crash_test.go`) does the same once for each kind of write that reconcile
  never makes: a repository's first reconcile (labels, the state branch, the
  dashboard issue), a landing under a stacked pull request, a retry and an
  eviction.
- **Dry runs** (`dryrun_test.go`, `dryrun_story_test.go`): a dry run before
  each reconcile of a queue's life, and of every command and dashboard box,
  makes no request that writes, moves no ref and saves no state; and the
  writes it reports are those the reconcile after it makes, up to a landing.
- **Racing writers** (`TestAReconcileThatLostTheStateRaceLeavesItToTheNext`):
  another writer saves the state mid-reconcile; the compare-and-swap refuses
  the stale write and the queue finishes from the state that won.
- **Invariants 3 and 4** follow from the planner: a batch's base is checked
  against the batch before it on every reconcile (golden plans for a moved
  base and abandoned chains), and only unbatched entries are offered to a
  build. The harness checks both on the state every reconcile saved, in
  every scenario and random history.
- **Invariants 9, 10 and 11**: random histories stack a third of new pull
  requests on an open one, half the seeds isolate pull requests by label
  and by path, and half put files in lanes and hold batches for more
  entries (`[batching] wait`). After every reconcile the harness checks
  that no batch holds an entry to isolate with another or entries of two
  lanes, and that no stacked entry is batched ahead of the one below or
  while the one below is queued outside every batch; at the end, that each
  landed pull request landed after every landed one its head is built on.
  Golden plans and `TestAStackLandsInOrderAndOutlivesItsBaseBranch` (both
  landing styles) and `TestLanesNeverShareABatch` (paths and a command)
  cover the rest.
- **Invariant 7**: batches are built with `git merge --squash` in a throwaway
  worktree (`internal/gitrepo`), with every git hook turned off, so no code
  runs: not a hook the runner's clone carries
  (`TestBuildingRunsNoHookOfTheClone`), and not one a pull request brings
  where the checkout's `core.hooksPath` looks (`TestABuildRunsNoHooks`).
- **Invariant 8**: `domain.Judge` refuses an empty set of requirements, and
  `domain.CombineRequirements` refuses to return one (unit tests);
  `TestABaseThatRequiresNothingLandsNothing` takes protection off a base
  with a passed batch, and the reconcile fails instead of landing it.
- **Fuzzing**: everything read from text someone else wrote. The
  configuration (as text, and as values the queue later trusts: globs, lane
  names, priority levels) and comment commands; the state file, which must
  either be refused or be one a reconcile can be planned from; the
  dashboard's boxes and the titles written into it; path globs, against
  their definition; check links; and the test budget's reader. Every change
  runs each seed corpus as tests; the nightly job fuzzes the configuration
  and comment-command parsers for ten minutes each.
- **Coverage**: per-package floors in `scripts/coverage-floors.txt`, checked
  in CI against the coverage every test gives each package.
- **Speed**: every test runs in parallel, each with its own fake GitHub and
  git repositories (copied from one made per process). `cmd/testbudget`
  fails CI when a package or test outgrows its budget and lists the slowest.

## Vocabulary in logs

Logs are structured (`log/slog`) and use these keys, always with the same
meaning: `entry` (a PullRequestNumber), `batch` (a BatchID), `attempt`,
`lane`, `commit` (abbreviated), `reason` (a WithdrawalReason or
EvictionReason), `action`, `base` (the base branch), `workflow_run` (a
workflow run's id).
