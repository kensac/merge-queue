# Contributing

Thank you for helping. Issues and pull requests are welcome.

## Before you start

Read [docs/design.md](docs/design.md). It defines the queue's vocabulary
(entry, batch, candidate commit, verdict, withdrawal, eviction, ...), the
lifecycles of entries and batches, and the invariants every change keeps.
Use its words, with its meanings, in code, logs, comments, configuration and
documentation. If a change needs a new concept, add it there first.

## How the code is laid out

- `internal/domain`: the pure core. It decides; it does no I/O. A change to
  what the queue decides is a change here, shown by a golden plan.
- `internal/executor`: reads a snapshot, steps the planner, applies its
  actions through the ports in `ports.go`.
- `internal/githubapi`, `internal/gitrepo`, `internal/statestore`,
  `internal/lanecommand`, `internal/notify`: the adapters behind the ports.
- `internal/cli`: the command line. It reads flags and the environment and
  wires the adapters to the executor.
- `internal/config`, `internal/commands`, `internal/setupcheck`: the
  configuration, the comment commands, and the check of a repository's
  wiring.
- `internal/fakegithub`: a fake GitHub over a real git repository, for tests.
  `internal/testutil` builds the git repositories they use.

## Making a change

```
go vet ./... && go test ./...           # about 20 seconds
golangci-lint run                       # .golangci.yml
go test ./internal/domain -update       # rewrite the golden plans, then read the diff
```

- A change to a decision comes with a golden plan
  (`internal/domain/testdata/plans/`) and, when it involves GitHub or git, a
  scenario in `internal/executor/scenario_test.go`.
- Keep the suite fast: tests run in parallel, each with its own fake GitHub
  and repositories. CI fails a package over 90 seconds or a test over 30
  under the race detector, and lists the slowest.
- Coverage may not fall below the floors in `scripts/coverage-floors.txt`.
- Errors say what the queue was doing (`fmt.Errorf("...: %w", err)`). Logs
  are structured with the keys in docs/design.md.
- Add a line under Unreleased in [CHANGELOG.md](CHANGELOG.md) for anything a
  user would notice.

## Landing

This repository lands its own changes through its own queue. When a pull
request is reviewed and green, label it `ready-to-merge` (or comment
`/queue`). A pull request that changes a workflow is merged by hand, since
the queue's token cannot push one.
