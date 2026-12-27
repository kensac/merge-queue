# The queue on GitHub Actions

How the queue's workflow is put together, how the action gets its binary, and
what it costs in Actions minutes. The [README](../README.md#quickstart) has
the setup; this is the detail behind it.

## The calling workflow

[`examples/merge-queue.yml`](../examples/merge-queue.yml) is the workflow to
copy. Every trigger runs the same reconcile: the events only decide when, so
a missed event costs latency, never correctness, and the schedule bounds
that latency.

Its `workflow_run` trigger names the workflows that produce your required
checks, as `[checks] workflows` does, and its `if:` conditions filter events
by the labels and the batch branch prefix in the configuration, before a
runner is spent. The action checks that the two agree.

It has two jobs:

- **`reconcile`** runs the queue, in the `merge-queue` concurrency group:
  one run at a time, queued rather than cancelled, since a run in progress
  may be landing a batch.
- **`command`** applies `/queue` comments, and the boxes ticked on the
  dashboard issue, with `mode: command`. Keep it out of the concurrency
  group: GitHub keeps one pending run per group and cancels the rest, and a
  comment's intent is only in its event until it is a label. The job turns
  it into a label, then dispatches a reconcile, since a label the workflow
  token sets starts no workflow.

Where an Actions policy limits the events of the queue's workflow, a workflow
of its own can run the action with `mode: command` on `issues` and
`reconcile-workflow:` set to the queue's workflow file.

### The tokens

- **The workflow token** (`github-token`, by default `github.token`) pushes
  batch branches and fast-forwards the base. It cannot bypass branch
  protection, so protection judges every landing, and it cannot push a
  change to `.github/workflows`, so the queue removes a pull request that
  makes one and says so: merge it directly.
- **The pull request token** (`pull-request-token`, the `MERGE_QUEUE_TOKEN`
  secret in the example) opens each batch's pull request and nothing else,
  because a pull request the workflow token opens starts no CI. A
  fine-grained token with pull requests write and no contents access is
  enough. Without it the run log and the job summary say which batch branch
  needs a batch pull request, and someone opens it:
  `gh pr create --base main --head merge-queue/batch-N --fill`.

## How the action gets its binary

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
  they start, which costs nothing. The watch polls the first batch's checks
  every five seconds by ETag, which GitHub does not count against the rate
  limit while nothing changed, so it lands within seconds of the last check.
  `watch-minutes: 0` costs about a minute per event instead, and lands a
  batch at the next event after its checks finish rather than at once.
- **Batches.** Each batch runs every `[checks] workflows` workflow once, on
  top of each pull request's own CI (cut short with `own_checks =
  "supersede"` when the pull request is batched before it finishes): 1/b
  runs per pull request in batches of b. A failed batch of n is bisected, up
  to about 2 log2(n) more runs to find the culprit; batches built on it are
  abandoned and their runs lost, unless `optimistic` or
  `pending_failure_depth` lets them stand. `retries` reruns only the failed
  jobs. A second stage runs only on batches whose first stage passed.
- **Commands.** Each `/queue` comment is one short job.
