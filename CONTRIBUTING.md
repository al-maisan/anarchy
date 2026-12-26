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

## Errors (Go code)

`internal/errlint` checks the rules marked *(lint)* on all non-test code;
it runs in `make test`. It finds the plain forms only, so review still
checks every rule. What it does not see: a deferred `Close` after a write
(rule 2); an error text reached another way than `Error()`, like
`strings.Contains(fmt.Sprint(err), …)` (rule 4); whether the comment
beside a `_` is a real reason (any comment passes); a format string that
is not a constant, and `%[1]w`; what an error text holds (rule 6) and
where it is printed (rule 7); test files.

1. **Never drop an error.** Handle it or return it. Where it truly cannot
   matter, assign it to `_` and say why in a comment on the same line
   *(lint)*. Allowed without a word: fmt's print functions (a failed log
   line has nowhere to go), writes to a `strings.Builder`, a
   `bytes.Buffer` or a hash, and a deferred `Close` of something that was
   only read.
2. **A write is checked to its end:** write, `Sync`, `Close`, rename.
   Return the first error; clean up after it as well as possible (`_ =`
   with the reason). No `errors.Join`: its text has line breaks, and one
   error is one log line.
3. **Add context once, with `%w`:** `fmt.Errorf("credential %s: %w", name,
   err)` *(lint: an error given to `Errorf` without a `%w` for it)*. Add only what
   the error does not say itself: errors of `os` name the operation and
   the path already.
4. **Tell errors apart by identity, never by text.** A caller that must
   act on one error gets a sentinel (`var ErrLocked = errors.New(…)`, with
   a comment that says what it means) or a type. Test with `errors.Is` and
   `errors.AsType`; never `==`, a type assertion, `errors.As` or
   `err.Error()` *(lint)*. One exception: `err == io.EOF` for "the input
   ends here". A reader returns a bare `io.EOF`, so `==` is the strict
   test.
5. **Error text:** lower case, no full stop, first what it is about
   (`caldav: …`, `smtp.port: …`), then the rule that was broken. A refusal
   names its rule, and its test asserts that text or sentinel, not just
   "an error". Fixed text is `errors.New` *(lint)*.
6. **No input in an error.** Its text is made of fixed strings, numbers
   and names we made or checked (a tenant name, a request ID, one of our
   file names). Never a guest's name, address or note, a token, a MAC, a
   key, a password, a body or a header. Data from outside (a request, an
   answer of the api, of Radicale or of the relay, a state file) that does
   not decode gets a fixed text (`run.json is malformed`), not the
   decoder's error: that can quote the input.
7. **Print once, at the edge.** Only `cmd/` and the run's log
   (`coreapp.App.Log`) print; everything else returns errors. An operator
   command prints its error once (`anarchy <command>: …`) and exits 1.
   Core's log carries counts, alert kinds and tenant labels only (design
   3.8, 3.14): a failed turn, pull, push or send is counted and named,
   its error is not printed (it can name a tenant or quote a server).
   That holds when core cannot start, too: an error about a tenant is
   printed under the tenant's label, without a file name or path that
   holds the tenant's name (`config.ServiceError`).
   anarchy-api logs the kind of a rejection and answers with a fixed code
   (design 3.15), nothing else.
8. **Fail closed.** On an error take the stricter way: refuse, pause, keep
   the file, send no mail. Never go on with a default value in its place.
9. **`panic`** only for a bug of ours that no input can reach. `recover`
   only at the three edges that have it (the HTTP handler, a tenant's
   turn, building a mail); it returns a fixed error without the panic
   value.
