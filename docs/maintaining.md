# Maintaining this repository

How the queue's own repository tests, lands and releases its changes.
[CONTRIBUTING.md](../CONTRIBUTING.md) says how to make a change.

## Develop

The queue is written in Go (`cmd/merge-queue`, `internal/`). v1 was Python;
v2 reads the state v1 wrote, and v1 ignores what v2 adds, so a repository can
move between them by its pin.

```
go vet ./... && go test ./...      # about 20s; add -race where cgo is available
go test -short ./...               # skips the two sweeps of the queue's logic
scripts/release-files.sh --check   # release/ matches what this source builds
```

## Try a change to the queue

Push the change to a branch here, point a branch of the calling repository's
workflow at it (`uses: kensac/merge-queue@<branch>`), and dispatch that
workflow on that branch with `dry_run` set. At a commit that is not a
release's source the action builds the queue from the checkout
([how](actions.md#how-the-action-gets-its-binary)).

## It lands its own changes

This repository lands every pull request through its own queue: label it
`ready-to-merge`. The queue that runs here
([.github/workflows/merge-queue.yml](../.github/workflows/merge-queue.yml),
[.github/merge-queue.toml](../.github/merge-queue.toml)) is pinned to a release
by commit, never to the branch under test, so a broken change cannot break
the queue that is landing it. Renovate moves the pin with each release.

What may land is decided by the `main` ruleset, which requires this
repository's CI by name (lint, both test jobs, coverage, macOS and Windows,
the release files, `go run` of the module and the e2e dry run). The queue
reads the same list from the ruleset, and the ruleset judges each
fast-forward.

A pull request that changes a workflow is merged by hand, as for any user of
the queue: the workflow token cannot push a workflow change.

## Release

On a branch, run `scripts/release-files.sh vX.Y.Z`, which also pins the
setup in the README and examples/merge-queue.yml to it, commit that with the
changelog, land it, then tag the landed commit `vX.Y.Z` and push the tag.
The release workflow builds, checks, attests and publishes; a tag with a
suffix (`v2.0.0-rc.1`) is a pre-release. A pre-release leaves the pins on
the last release, and the test that checks them skips until the next
release.
