# Contributing

Thank you for helping. Issues and pull requests are welcome: a bug report
or a feature request starts from a
[form](https://github.com/kensac/merge-queue/issues/new/choose), a
vulnerability from [SECURITY.md](SECURITY.md), and everyone taking part
follows the [code of conduct](CODE_OF_CONDUCT.md).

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

You need Go, at the version in `go.mod` or later, and git. Nothing else is
installed: the tests run against a fake GitHub over real git repositories
they create, so a fresh clone needs no token and no network beyond fetching
the modules.

```
git clone https://github.com/kensac/merge-queue && cd merge-queue
make check
```

`make check` is what to run before opening a pull request: formatting, `go
vet`, every test and the linter, as CI's lint and test jobs do. `make` alone
lists the targets. Each is one command, for a machine without make:

| | |
|---|---|
| `make test` | `go test ./...` (about 20 seconds; `make test-race` adds `-race` where a C compiler is available, as CI does) |
| `make test-short` | `go test -short ./...`, which skips the two sweeps of the queue's logic |
| `make lint` | `golangci-lint run` with `.golangci.yml`, at the version `.github/workflows/go.yml` pins, run with `go run` so it needs no install |
| `make fmt` | `gofmt -w .` |
| `make update-golden` | `go test ./internal/domain -update`, which rewrites the golden plans, and `go test ./internal/config -run TestTheReferenceIsCurrent -update`, which rewrites docs/configuration.md. Then read the diff: it is the change in what the queue decides |
| `make build` | `go build -o merge-queue ./cmd/merge-queue` |

To see what a build of your change would do to a real repository without
writing anything, `make build`, then from a checkout of that repository,
with `gh` signed in: `<path to this clone>/merge-queue run --dry-run`.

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

## Opening a pull request

The queue lands a pull request as one commit: its title, with its number, is
the subject, and its body is the message, word for word. Write both as a
commit message: a title that is a sentence saying what changed (see `git
log`), and a body saying why and how it was tested.

## Landing

This repository lands its own changes through its own queue. When a pull
request is reviewed and green, label it `ready-to-merge` (or comment
`/queue`). A pull request that changes a workflow is merged by hand, since
the queue's token cannot push one.
