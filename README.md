<p align="center"><img src="docs/logo/anarchy-logo.svg" alt="anarchy logo" width="128"></p>

# anarchy

A self-hosted booking page for CalDAV calendars: guests pick a free slot,
confirm by email, and the appointment lands in the host's calendar.
Built for people who run their own server and want to offer calendars and
booking pages to their circle, without tracking and without a big platform.

**Status:** in development, not usable yet. The design is in
[`docs/design.md`](docs/design.md); the work is tracked in the
[v1 epic](https://github.com/al-maisan/anarchy/issues/2).

## Build

Needs Go 1.27 (the toolchain is pinned in `go.mod`).

```sh
make build && bin/anarchy version
```

Checks (CI runs all of them): `make lint` (gofmt, vet, staticcheck,
shellcheck), `make test`, `make test-scripts`, `make fuzz` (every `Fuzz…`
target for a short time; CI runs it in 4 parallel shards and prints a
failing input base64-encoded in the log), `make spdx` (licence line of
every source file), `make licences` (licence allow-list of Go
dependencies), `make vuln` (govulncheck), `make repro` (two builds must be
byte-identical), `make secrets` (gitleaks over the git history), `make examples`
(the deployment examples), `make radicale` (integration tests against a
throwaway Radicale 3.5.3 with the shipped rights file; needs python3 and
network; in CI, `CLI_SANDBOX=1` then installs the examples on the runner
and runs `anarchyctl check` and `tenant pause` / `resume` as root under the
full sandbox), `make go-version`
(fails when a newer Go patch release of the pinned toolchain is out; CI
runs it daily).

GitHub turns off scheduled workflows in a public repo after 60 days
without activity. Then the daily checks stop without a warning: turn the
schedule back on in the Actions tab ("Enable workflow").

## Legal

Each operator is responsible for their own instance. This project gives no
legal advice.

## Security

Please report security problems privately through GitHub's
"Report a vulnerability" button on this repository, not in public issues.

## Licence

GNU Affero General Public License, version 3 or (at your option) any later
version (AGPL-3.0-or-later). See [`LICENSE`](LICENSE).

The deployment examples in [`examples/`](examples/) are under the MIT
licence (see [`examples/LICENSE`](examples/LICENSE)).

Contributions: see [`CONTRIBUTING.md`](CONTRIBUTING.md).

Copyright (C) 2026 Muharem Hrnjadovic
