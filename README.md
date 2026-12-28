<p align="center"><img src="docs/logo/anarchy-logo.svg" alt="anarchy logo" width="128"></p>

# anarchy

**A self-hosted booking page for CalDAV calendars on Radicale.**

[![ci](https://github.com/al-maisan/anarchy/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/al-maisan/anarchy/actions/workflows/ci.yml)

Guests pick a free slot, confirm by email, and the appointment lands in the
host's calendar.

> In development, **not ready for real use yet**. See [Status](#status).

<p align="center"><img src="docs/screenshot-booking.png" alt="The booking page: a week view with free slots" width="640"></p>

The booking page (week view) with example data: the web app from
`make web` in headless Chrome, against a real `anarchy api`.

## Why

Built for people who run their own server and want to offer calendars and
booking pages to their circle, without tracking and without a big platform.

- The appointments live in your own Radicale; anarchy reads and writes
  them over CalDAV.
- The public part (`anarchy api`) holds no calendar or mail password.
- The booking page is a static web app.
- Free software: AGPL-3.0-or-later.

## Contents

- [Status](#status)
- [How it works](#how-it-works)
- [Build and test](#build-and-test)
- [Run](#run)
- [Configuration](#configuration)
- [Documentation](#documentation)
- [Legal](#legal)
- [Security](#security)
- [Licence](#licence)

## Status

In development, **not ready for real use yet**. There is no release and no
install guide. The tags `v0.1.0` and `v0.2.0` only mark finished phases of
the [v1 epic](https://github.com/al-maisan/anarchy/issues/2).

Works today, on one host:

- A guest books a slot, confirms by email, cancels, reschedules, and can
  ask to never get mail again.
- The host can move or cancel a booking with the links in the notice mail.
- Booking limits, mail budgets and the clean-up of old data.
- The CLI: `check`, `cancel --request`, `tenant pause` / `resume`,
  `nomail --remove`, `resume --accept-clock`, `migrate`. An upgrade from
  v0.1.0 or v0.2.0 needs one `migrate` (request state version 1 to 2);
  the steps are in [examples/README.md](examples/README.md#upgrade).

How this is tested: CI runs confirm, cancel, move, the clean-up of old
events and `check` against a throwaway Radicale, and the pages in headless
Chrome against a real `anarchy api`. Booking limits, mail budgets and
never-mail are unit tests with fakes. No CI job runs the installed services
end to end.

Not built yet. The design describes all of these; do not rely on any of
them:

- The tenant commands `delete`, `export`, `reset-password` and
  `reissue-service` ([#30]).
- The guard for a changed sender address, and `check` listing old sender
  addresses ([#35]). **Do not change the sender address (`smtp`
  `sender`) while future bookings exist**: calendar updates for those
  bookings break, and nothing stops you.
- The check that the state quotas fit the state filesystem ([#129]).
- The alert sender, the status file, the daily summary and the heartbeat
  ([#32], [#33]). Core only writes `alert …` lines to its log and
  pauses pages. Until then watch core's journal for lines with `alert`,
  and for the two fault lines that have no alert kind: `incoming: N
  copies cannot be read or removed` (a request that core took from the
  api but cannot read: it waits until you fix the file), `temp files
  of a killed run: not all removed` and `marker of a killed run without
  a tenant name: removed`
  (`journalctl -u anarchy-core | grep -E 'alert|incoming:|temp files|marker'`).
- The firewall watchdog ([#37]) and the "core stalled" check ([#33]):
  nothing reloads missing firewall rules or tells you that core stopped
  running.
- The commands `status`, `summary`, `rebuild`, `restore-events`,
  `gone --apply`, `keys add` / `retire` / `replace-all` (no key rotation),
  `cancel --tenant`, `cancel --address` ([#30], [#32],
  [#34], [#35]). A page paused with `gone_mass` is cleared by hand
  ([`examples/README.md`](examples/README.md#clearing-gone_mass)).
- The weekly `warm` timer, the alert "calendar too large", the
  package hook that runs `warm` after a Radicale upgrade and the
  version notice in `check` ([#168]).
- Isolation levels 2 to 4 ([#36], [#41] to [#43]).
- The setup script, the install guide, the incident runbook and the
  acceptance script ([#36], [#38], [#40]); signed releases
  ([#39]).

## How it works

One binary, `anarchy`, runs as two services that share no memory:

- `anarchy api`: the public part. It answers the booking page's requests,
  keeps everything in memory and holds no calendar or mail password.
- `anarchy core`: the private part. A timer starts it again and again; it
  fetches the requests from the api, reads and writes the calendar in
  Radicale (CalDAV) and sends the mails (SMTP).

The booking page itself is a static web app in [`web/`](web/README.md),
served by a reverse proxy (Caddy in the example).

## Build and test

Needs Go 1.27 (the toolchain is pinned in `go.mod`).

```sh
make build && bin/anarchy version   # also builds bin/anarchy-provision
```

Run every check before each push (this is what CI runs):

```sh
make ci
```

`make ci` runs on Linux x86-64 only (`make secrets` downloads a Linux
x86-64 `gitleaks`). It also needs `shellcheck`, `python3`, `curl`,
`sha256sum` and network access.
The browser test is skipped without Chrome; the checks of the examples skip
`systemd-analyze`, `nft` and `caddy` when they are missing (CI has them all).

The single targets:

| Target | What |
|---|---|
| `make lint` | gofmt, `go mod tidy`, vet, staticcheck, shellcheck |
| `make test` | the Go tests, with the race detector (CI: 3 parallel jobs, see `PART` in the Makefile); they include the check of the error rules (`internal/errlint`, see `CONTRIBUTING.md`) |
| `make test-web` | the web app in headless Chrome against a real anarchy-api |
| `make test-scripts` | the tests of the scripts |
| `make fuzz` | every `Fuzz…` target for a short time (CI: 8 parallel shards; a failing input is printed base64-encoded in the log) |
| `make spdx` | the licence line of every source file |
| `make licences` | the licence allow-list of the Go dependencies |
| `make vuln` | govulncheck |
| `make repro` | two builds must be byte-identical |
| `make secrets` | gitleaks over the git history |
| `make examples` | the deployment examples |
| `make radicale` | integration tests against a throwaway Radicale 3.5.3 with the shipped rights file. In CI, `CLI_SANDBOX=1` then installs the examples on the runner and runs `anarchyctl tenant add` (an existing user and a new account) / `set` / `show`, `check` with the live probe and `tenant pause` / `resume` as root under the full sandbox |

Not part of `make ci`: `make go-version` (fails when a newer Go patch
release of the pinned toolchain is out; `deps.yml` runs it every 6 hours), `make web`
(copies the web app to `bin/web/` for installing) and `make hooks`
(maintainers, see [`CONTRIBUTING.md`](CONTRIBUTING.md)).

### CI

GitHub turns off scheduled workflows in a public repo after 60 days
without activity. Then the checks stop; GitHub itself gives no warning,
the daily digest below does. Turn the schedule back on in the Actions tab
("Enable workflow").

`deps.yml` runs govulncheck every 6 hours and on pull requests, and
`make go-version` every 6 hours. It sends no messages and needs no
secrets: the maintainer's daily digest, outside this repo, reads the public
runs and reports failed runs on `main`, new Dependabot pull requests, and a
day without a scheduled run (the schedule is off).

## Run

There is no install guide yet. [`examples/`](examples/README.md) has what
one host needs: systemd units, the firewall table, the Caddy config, the
Radicale rights file, and a table that says where each file goes.

- `anarchy api` only starts with the two sockets systemd hands over;
  `anarchy core` needs systemd's state and credentials directories. So run
  them from the example units, not by hand.
- No subcommand except `version` runs as root. Root uses
  `anarchyctl <subcommand>` (in `examples/scripts/`), which runs it as the
  `anarchy-core` user. `anarchyctl tenant add`, `show` and `set` run the
  root helper `anarchy-provision` instead, in its own sandbox: it is the only
  writer of Radicale's users file, the tenant list and the tenant files.
  `tenant add` makes the Radicale accounts, collections and passwords
  itself (Radicale must check bcrypt lines, see
  [`examples/README.md`](examples/README.md#radicale)).
- `anarchyctl check` first runs the helper's live probe of Radicale's
  rights (a probe user must get 403 on what is not its own), then reads
  the whole configuration and tests each tenant's calendar access. Run it
  after every change.

## Configuration

All files are TOML. Start from the two examples; their comments give every
default and range.

| File | Example | What |
|---|---|---|
| `/etc/anarchy/anarchy.toml` | [`examples/anarchy.toml`](examples/anarchy.toml) | main config: public URL, Radicale, SMTP, limits, defaults for all tenants |
| `/etc/anarchy/tenants.list` | none: `anarchyctl tenant add` writes it | the pages, their Radicale users and the deleted names; not to be edited |
| `/etc/anarchy/tenants/<name>.toml` | [`examples/tenant.example.toml`](examples/tenant.example.toml) | one booking page: names, time zone, weekly hours; written with `anarchyctl tenant set <name> < file` |
| `/etc/anarchy/credentials/` | [`examples/README.md`](examples/README.md) | keys and passwords, one file each |

- The file name is the page name, which `tenant add` makes: the first name,
  a hyphen and 6 random characters. Only a page in the tenant list has a
  page; a tenant file not in it has none, and `anarchyctl check` names it.
- An unknown key or a value out of range is refused. A broken main config
  stops core; a broken tenant file only switches that page off.
- Per-IP limits are off by default. To turn them on, set `trusted_proxy =
  true` and `client_ip_header`, and make the proxy overwrite that header
  ([`examples/README.md`](examples/README.md#per-ip-limits)).
- Set `source_url` in the main config whenever you run changed code (AGPL
  section 13). Today core only catches a build with uncommitted changes
  or without VCS info: it does not start without `source_url`. A fork
  with committed changes starts without it and must set `source_url`
  itself ([#120]). The page's "Source" link does not use `source_url`
  yet: it always points to the upstream repository ([#120]).
- Back up the master keys and the never-mail key
  (`/etc/anarchy/credentials/master/`, `nomail.key`). A lost master key
  breaks the links in mails already sent and the marks on the booking
  events of its epoch: core never deletes those old events, and `rebuild`
  will not be able to use them. A lost never-mail key empties the
  never-mail list: people who opted out get mail again. Keep the backup
  as secret as the keys: anyone with a master key can forge cancel and
  reschedule links. What else to back up (the never-mail list in core's
  state, Radicale's users file, the tenant files, the calendars): the
  table in [design 3.21](docs/design.md#321-isolation-levels-operator-install-where-things-live).
- Video rooms (only with `video_url_template`): each booking gets its own
  room link. The room name is made from a secret key, so it cannot be
  guessed. But the link is all one needs to join, and it is in the
  calendar event and in the mails to guest and host; a forwarded mail
  passes it on. For sensitive calls turn on a lobby (waiting room) or a
  password in your video service.

The examples cover isolation level 1 (everything on one host). The design
says: "if this server holds things worth more than your calendars, use
level 2 or 3". These levels are not built yet. Until then, do not run
anarchy on a server that holds things worth more than your calendars.

## Documentation

- [`docs/design.md`](docs/design.md): the full design (long).
- [`docs/slides.md`](docs/slides.md): a shorter walk through the design.
- [`docs/sync-api.yaml`](docs/sync-api.yaml): the API between core and api.
- [`web/README.md`](web/README.md): the web app.
- [`examples/README.md`](examples/README.md): the deployment examples.
- [`SECURITY.md`](SECURITY.md): how to report a security problem.
- [`CONTRIBUTING.md`](CONTRIBUTING.md): rules for issues and code.

## Legal

Each operator is responsible for their own instance. This project gives no
legal advice.

## Security

Please report security problems privately through GitHub's
"Report a vulnerability" button on this repository, not in public issues.
See [`SECURITY.md`](SECURITY.md).

## Licence

GNU Affero General Public License, version 3 or (at your option) any later
version (AGPL-3.0-or-later). See [`LICENSE`](LICENSE).

The deployment examples in [`examples/`](examples/) are under the MIT
licence (see [`examples/LICENSE`](examples/LICENSE)).

Contributions: see [`CONTRIBUTING.md`](CONTRIBUTING.md).

Copyright (C) 2026 Muharem Hrnjadovic

[#30]: https://github.com/al-maisan/anarchy/issues/30
[#32]: https://github.com/al-maisan/anarchy/issues/32
[#33]: https://github.com/al-maisan/anarchy/issues/33
[#34]: https://github.com/al-maisan/anarchy/issues/34
[#35]: https://github.com/al-maisan/anarchy/issues/35
[#36]: https://github.com/al-maisan/anarchy/issues/36
[#37]: https://github.com/al-maisan/anarchy/issues/37
[#38]: https://github.com/al-maisan/anarchy/issues/38
[#39]: https://github.com/al-maisan/anarchy/issues/39
[#40]: https://github.com/al-maisan/anarchy/issues/40
[#41]: https://github.com/al-maisan/anarchy/issues/41
[#43]: https://github.com/al-maisan/anarchy/issues/43
[#120]: https://github.com/al-maisan/anarchy/issues/120
[#129]: https://github.com/al-maisan/anarchy/issues/129
[#168]: https://github.com/al-maisan/anarchy/issues/168
