<!--
Replace this whole comment. The queue lands a pull request as one commit
whose subject is the title and whose message is this body, word for word,
so write both as you would a commit: a title that is a sentence saying what
changed, and a body saying why and how it was tested.

Before asking for review (CONTRIBUTING.md has the detail):

- `make check` passes: formatting, vet, the tests and the linter.
- A change to what the queue decides comes with a golden plan
  (internal/domain/testdata/plans/), and a scenario in
  internal/executor/scenario_test.go when it involves GitHub or git.
- Anything a user would notice has a line under Unreleased in CHANGELOG.md.
- New words for new concepts are in docs/design.md first.

A pull request that changes .github/workflows is merged by hand: the queue's
token cannot push a workflow change.
-->
