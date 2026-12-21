# Contributing

Thanks for your interest in anarchy. Please read this before you open an
issue or a pull request.

## Security problems

Never in a public issue: see [`SECURITY.md`](SECURITY.md).

## No data from real installations

Issues, pull requests, commit messages and code must not contain host
names, domains, addresses, names of people, logs or configuration of a real
installation. Use `example.org`, documentation addresses (RFC 5737) and
synthetic data. Deployment problems are handled privately.

## Maintainer setup: the private-word gate

`make hooks` installs a pre-push hook (`scripts/pre-push`) that refuses a
push when a new commit, file name, branch or tag name holds a private word,
the maintainer's name or address, or the GitHub account outside the module
path; when author or committer is not an expected identity; when a date is
not UTC; or when a commit is not signed by the expected key. The word list,
identities and key fingerprint live outside the repo, in
`~/.config/anarchy/` (mode 600); see `scripts/gate-lib.sh`. Commit with
`TZ=UTC`. Create PRs and issues through `scripts/gh-checked.sh pr create …`,
which runs the same check on the text first.

## Contributor licence agreement

Outside contributions are accepted under a contributor licence agreement
(CLA). The CLA text and its check do not exist yet, so **no outside pull
request can be merged for now**. Issues are welcome.

## Code rules

- Licence: AGPL-3.0-or-later. Every file carries
  `SPDX-License-Identifier: AGPL-3.0-or-later` in its first 5 lines (files
  under `examples/`: `MIT`), except Markdown, licence texts, `go.mod`,
  `go.sum`, images, test data and vendored files. `make spdx` checks this.
- Go standard library first; a new dependency needs a written reason, a
  licence check and `govulncheck`.
- Tests for all new behaviour. Before a PR: `make lint test test-scripts spdx licences`.
- Commits are signed.
