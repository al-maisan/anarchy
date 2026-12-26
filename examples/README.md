# examples

Deployment examples (systemd units, proxy snippets, firewall rules, the
Radicale rights file, scripts). Everything in this directory is under the
MIT licence (see [`LICENSE`](LICENSE)), so operators can copy and adapt it
freely. Source files here carry `SPDX-License-Identifier: MIT`.

## One host (isolation level 1, design 3.9)

| File | Install as | What |
|---|---|---|
| `sysusers.d/anarchy.conf` | `/etc/sysusers.d/` | users `anarchy-api` (950) and `anarchy-core` (951), fixed UIDs for the nft rules |
| `tmpfiles.d/anarchy.conf` | `/etc/tmpfiles.d/` | `/run/anarchy`, `/etc/anarchy/…` (credentials root-only), the export directory, migrate's copy place `/var/lib/anarchy-migrate` |
| `nft/anarchy.nft` | load at boot (e.g. from `/etc/nftables.conf`) | own table `inet anarchy`: sync port only for core's UID, core's outbound traffic |
| `scripts/anarchy-check-rules` | `/usr/local/lib/anarchy/` | `ExecStartPre=` check: table loaded, sync-port rule, unprivileged port start above the port |
| `systemd/anarchy-api.socket`, `anarchy-sync.socket`, `anarchy-api.service` | `/etc/systemd/system/` | anarchy-api with its two handed-over sockets, no network of its own |
| `systemd/anarchy-core.service`, `anarchy-core.timer` | `/etc/systemd/system/` | anarchy-core, a oneshot 30 s after the previous run |
| `systemd/anarchy-core.service.d/shared.conf`, `anarchy-cli.service.d/shared.conf` (a symlink to it) | `/etc/systemd/system/` (copy with `cp -a`, so the symlink stays) | what core and the CLI share: user, state, lock, credentials, sandbox, limits, rules check |
| `scripts/anarchyctl` | `/usr/local/sbin/` | root runs the CLI through it (`anarchyctl check`, `resume`, `migrate`, `cancel --request <id>`, `tenant pause <tenant>`, `tenant resume <tenant>`, `nomail --remove -` with the address on stdin): the subcommand runs as anarchy-core in the transient unit `anarchy-cli.service` |
| `systemd/var-lib-anarchy.mount` | `/etc/systemd/system/` | core's state on its own small filesystem (create the image as its comment says) |
| `caddy/Caddyfile` | your Caddy config | TLS, the web app from `/usr/share/anarchy/web` (`make web` builds it into `bin/web/`; only its routes, 404 for the rest), `/api/*` to the unix socket with a header allowlist |

The Caddyfile needs Caddy 2.6.4 or newer (`request_buffers` and
`response_buffers` first appear there); Debian 13's `caddy` package (2.6.2)
is too old and refuses the file. CI tests the example with Caddy 2.11.9.

Before you load the rules, set the defines at the top of `anarchy.nft`
(Radicale address, SMTP port, your DNS resolvers) and check them with
`nft -c -f anarchy.nft`. Credentials go to `/etc/anarchy/credentials/`:
`sync.key`, `nomail.key`, `smtp.user`, `smtp.password` as files, the master
keys as `master/<epoch>` and the Radicale service passwords as
`radicale/svc_<user>`.

`make examples` checks these files: the units parse with no unknown key and
score at most 1.5 in `systemd-analyze security` (read with their drop-ins); the settings the design
names are there and agree across the files (core's time limits and address
families, the CLI's drop-in being the same file as core's, the `ExecStartPre=` checks, the sync port, the UIDs, the sysctl);
the table loads and the rules check fails closed; another local user cannot
connect to the sync port; core's network paths work without `AF_UNIX`; and
the Caddyfile is valid, passes no backend header on `/api/*` (except
`Retry-After` and `Allow` on their statuses), buffers requests and answers,
and serves the web app only on its routes.


## Upgrade

A release whose request state version is newer than the installed one
(design 3.5; v0.1.0 and v0.2.0 wrote version 1, later builds version 2)
needs one `migrate`. Until it ran, core refuses the old request files.
In this order, as root:

1. `systemctl stop anarchy-core.timer`, then wait until `anarchy-core.service`
   is no longer active (no run may start on the old files).
2. Install the new binary and the example files of the release (at least
   `tmpfiles.d/anarchy.conf` with `systemd-tmpfiles --create`, and
   `scripts/anarchyctl`).
3. `anarchyctl migrate --copy-to /var/lib/anarchy-migrate/<new name>`: it
   copies every file it changes there first. The copies hold guest data.
4. `systemctl restart anarchy-api.service`, then `systemctl start anarchy-core.timer`.
5. Once the new build works, delete the copy directory. If you forget,
   `systemd-tmpfiles-clean` deletes copies about 90 days after their last use.

Rollback works only before step 4: stop again, copy the files from the copy
directory back into `/var/lib/anarchy/tenants/<tenant>/requests/`
(`cp -p`, so they stay anarchy-core's), and put the old binary back. Once
the new build has run, it may have written new files in the new version,
which an older build refuses (it fails closed).

## Radicale

`radicale/rights` is the rights file of design 3.17: a service user
`svc_<user>` reads only `<user>/calendar` and reads and writes only
`<user>/bookings`; everybody else gets what Radicale's "owner only" gives.
Switch Radicale once to it (`[rights] type = from_file`,
`file = /etc/radicale/rights` or where you put it) and restart Radicale
once; adding a tenant never changes it. Own rules go after the third rule,
at your own risk. `make radicale` runs the rights tests against it.

## Adding a page by hand

Until `anarchyctl tenant add` and `set` exist (#25), root does this for a
page `<name>` (3 to 30 characters of `a-z`, `0-9`, `-`):

1. Radicale: the user `<name>` and the service user `svc_<name>` in
   Radicale's users file, and the two calendar collections
   `<name>/calendar` and `<name>/bookings`, created as the user `<name>`.
   Core creates neither.
2. The service user's password, one line, in
   `/etc/anarchy/credentials/radicale/svc_<name>` (root only, like the
   other credentials).
3. The tenant file `/etc/anarchy/tenants/<name>.toml` from
   `tenant.example.toml`, owner `root:anarchy-core`, mode `0640`. Core
   does not check owner or mode: a file others can write lets them change
   the page.
4. `anarchyctl check`.

## Clearing `gone_mass`

When one gone-event pass finds more than 2 booked events missing from a
page's bookings collection, core changes nothing, pauses the page with
`gone_mass` and logs `alert gone_mass` (design 3.13). Until
`anarchy gone --apply` exists (#35), clear it by hand, as root:

1. Restore the missing events first (for example from your Radicale backup).
   Otherwise the next pass pauses the page again, or, with 2 or fewer still
   missing, cancels those bookings.
2. Find the paused pages: `grep -l '"gone_mass":true' /var/lib/anarchy/tenants/*/core.json`
3. Clear it as anarchy-core, under core's lock. It prints `cleared`, or
   `NOT cleared`: check the file. `NOT cleared` changes nothing only while a
   core run holds the lock (run it again) or when the file has no
   `gone_mass`: `f=/var/lib/anarchy/tenants/<name>/core.json; sudo -u anarchy-core flock -n /var/lib/anarchy/lock sh -c 'grep -q ",\"gone_mass\":true" "$1" && sed -i "s/,\"gone_mass\":true//" "$1" && ! grep -q gone_mass "$1"' _ "$f" && echo cleared || echo "NOT cleared"`

Not here yet: the firewall watchdog and the nginx example (#37), the alert
sender (#33), the setup script and install guide (#36).
