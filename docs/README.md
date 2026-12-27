# Documentation

| | read it when |
|---|---|
| [getting-started.md](getting-started.md) | you are setting the queue up: from nothing to the first landed pull request, with what each step looks like |
| [configuration.md](configuration.md) | you want to change what the queue does: every key of `.github/merge-queue.toml`, with its default |
| [troubleshooting.md](troubleshooting.md) | something is wrong: the queue's messages by symptom, and what to do about each |
| [design.md](design.md) | you want to know how it works, or to change it: the vocabulary, the lifecycles, the invariants and how each is tested |

Elsewhere in the repository:

- [README.md](../README.md): what the queue is, who it is for, the action's
  inputs and what it costs in Actions minutes.
- [examples/merge-queue.yml](../examples/merge-queue.yml) and
  [examples/merge-queue.toml](../examples/merge-queue.toml): the workflow
  and a commented configuration to copy.
- [CONTRIBUTING.md](../CONTRIBUTING.md): how to build, test and land a
  change to the queue itself.
- [CHANGELOG.md](../CHANGELOG.md): what each release changed.
- [SECURITY.md](../SECURITY.md): how to report a vulnerability.
