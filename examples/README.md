# examples

Deployment examples (systemd units, proxy snippets, firewall rules, the
Radicale rights file, scripts). Everything in this directory is under the
MIT licence (see [`LICENSE`](LICENSE)), so operators can copy and adapt it
freely. Source files here carry `SPDX-License-Identifier: MIT`.

## One host (isolation level 1, design 3.9)

| File | Install as | What |
|---|---|---|
| `sysusers.d/anarchy.conf` | `/etc/sysusers.d/` | users `anarchy-api` (950) and `anarchy-core` (951), fixed UIDs for the nft rules |
| `tmpfiles.d/anarchy.conf` | `/etc/tmpfiles.d/` | `/run/anarchy`, `/etc/anarchy/…` (credentials root-only), the export directory |
| `nft/anarchy.nft` | load at boot (e.g. from `/etc/nftables.conf`) | own table `inet anarchy`: sync port only for core's UID, core's outbound traffic |
| `scripts/anarchy-check-rules` | `/usr/local/lib/anarchy/` | `ExecStartPre=` check: table loaded, sync-port rule, unprivileged port start above the port |
| `systemd/anarchy-api.socket`, `anarchy-sync.socket`, `anarchy-api.service` | `/etc/systemd/system/` | anarchy-api with its two handed-over sockets, no network of its own |
| `systemd/anarchy-core.service`, `anarchy-core.timer` | `/etc/systemd/system/` | anarchy-core, a oneshot 30 s after the previous run (the `core` subcommand comes with issue #12) |
| `systemd/var-lib-anarchy.mount` | `/etc/systemd/system/` | core's state on its own small filesystem (create the image as its comment says) |
| `caddy/Caddyfile` | your Caddy config | TLS, the web app from `/usr/share/anarchy/web` (`make web` builds it into `bin/web/`; only its routes, 404 for the rest), `/api/*` to the unix socket with a header allowlist |

Before you load the rules, set the defines at the top of `anarchy.nft`
(Radicale address, SMTP port, your DNS resolvers) and check them with
`nft -c -f anarchy.nft`. Credentials go to `/etc/anarchy/credentials/`:
`sync.key`, `nomail.key`, `smtp.user`, `smtp.password` as files, the master
keys as `master/<epoch>` and the Radicale service passwords as
`radicale/svc_<user>`.

`make examples` checks these files: the units parse with no unknown key and
score at most 1.5 in `systemd-analyze security`, the table loads, the rules
check fails closed, and the Caddyfile is valid, passes no backend header on
`/api/*` and serves the web app only on its routes.

## Radicale

`radicale/rights` is the rights file of design 3.17: a service user
`svc_<user>` reads only `<user>/calendar` and reads and writes only
`<user>/bookings`; everybody else gets what Radicale's "owner only" gives.
Switch Radicale once to it (`[rights] type = from_file`,
`file = /etc/radicale/rights` or where you put it) and restart Radicale
once; adding a tenant never changes it. Own rules go after the third rule,
at your own risk. `make radicale` runs the rights tests against it.

Not here yet: the firewall watchdog and the nginx example (#37), the alert
sender (#33), the setup script and install guide (#36).
