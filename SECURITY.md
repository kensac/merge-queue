# Security policy

## Supported versions

Security fixes are made in a new release on top of the latest one; earlier
releases are not patched. The
[releases](https://github.com/kensac/merge-queue/releases) page shows the
latest. Pin the action to it by commit, as the README says.

## Reporting a vulnerability

Report it privately, through GitHub:
[Security, Report a vulnerability](https://github.com/kensac/merge-queue/security/advisories/new).
The report is visible only to you and the maintainers, and needs nothing
but a GitHub account. Do not open a public issue or pull request for it.

If that page is not available to you, open an issue that says only that you
have a security report, with no detail, and a maintainer will open a private
advisory with you.

Say, as far as you can:

- the release or commit affected;
- what an attacker needs (to open a pull request, to comment, to write to
  the repository) and what they gain;
- the configuration and the steps that show it.

A confirmed report is fixed in a new release, with a published advisory that
credits you unless you ask otherwise.

## What counts

The queue runs in a repository's Actions with a token that can write to it,
on `pull_request_target`, so it handles text that anyone who can open a pull
request controls: titles, bodies, branch names, labels, comments and check
names. These are vulnerabilities:

- a pull request, comment or issue from someone without write access that
  makes the queue run their code, land a commit, change a label or reveal a
  secret;
- a landing that branch protection or the required checks should have
  refused ([docs/design.md](docs/design.md), invariant 1);
- the action running a binary other than the one whose checksum is committed
  at the pinned commit;
- a token, webhook URL or signing secret written to a log, a comment, the
  state file or a notification.

A person with write access doing what write access already allows (pushing
to the base where nothing protects it, labelling a pull request) is not one:
the queue enforces what GitHub does and adds no permissions of its own.
