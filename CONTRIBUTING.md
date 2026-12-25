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

`make hooks` builds the private-word gate (`cmd/anarchy-gate`,
`internal/gate`) and installs it as the pre-push hook. It refuses a push
when a new commit, file name, branch or tag holds a private word, the
maintainer's name or address, or the GitHub account outside the module
path; when author, committer or tagger is not an expected identity; when a
date is not UTC; or when a commit pushed to `main`, or a tag, is not signed
by the expected key (work commits on other branches may be unsigned).
Every line of a pushed commit or tag must have an exact known form
(headers, signature armor, a plain OpenPGP signature packet), so no part
of an object carries unchecked text; only commits and annotated tags may
be pushed. It checks against the tracking refs of the remote being pushed
to, so push to a named remote whose push and fetch URL are the same.

The word list (RE2 regexes, matched without case), identities, key
fingerprint and module path live outside the repo, in `~/.config/anarchy/`
(mode 600). The gate is built into `~/.config/anarchy/hook/`, so the
checked-out branch cannot change or drop it: run `make hooks` again after
it changed (the hook says when the sources differ). Commit with `TZ=UTC`;
tag with `git tag -s`. Create PRs, issues, comments and reviews, and make
API calls that post text, through `scripts/gh-checked.sh pr create …`
(`pr` and `issue` with `create`, `edit`, `comment` or `close`; `pr review`;
`api`), which runs the same check on the text first (no editor, browser or
prompts).

Limits of the gate (known, accepted): `git push --no-verify` skips it;
words split over two lines, look-alike letters from other scripts, and
words inside encoded or compressed data (base64, archives, images) are
not found.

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
- Tests for all new behaviour. Before every push: `make ci` (what CI runs).
- Commits on `main` and release tags are signed (one squash commit per PR).
