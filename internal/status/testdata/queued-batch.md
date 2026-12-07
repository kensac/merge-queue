<!-- merge-queue-status -->
**Merge queue:** Testing in batch 4 (waiting on: check).

Batch 4 on [`merge-queue/batch-4`](https://github.com/o/r/tree/merge-queue/batch-4): #3, #9. Testing commit `bbbbbbb` ([CI](https://ci/run/1)).

When the required checks pass on that commit, main fast-forwards to it and this PR is closed with a link to its commit.

Pushing to this branch removes it from the queue. `/queue dequeue` or removing `ready-to-merge` takes it out.