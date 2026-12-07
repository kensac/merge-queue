<!-- merge-queue-status -->
**Merge queue:** Queued, position 3 of 3; this PR's own checks are waiting on: check.

It joins a batch once its own required checks pass on its head.

Pushing to this branch removes it from the queue. `/queue dequeue` or removing `ready-to-merge` takes it out.