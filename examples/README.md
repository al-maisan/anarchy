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
| `scripts/anarchyctl` | `/usr/local/sbin/` | root runs the CLI through it (`anarchyctl check`, `resume`, `migrate`, `cancel --request <id>`, `tenant pause <tenant>`, `tenant resume <tenant>`, `nomail --remove -` with the address on stdin, `warm [--tenant <tenant>]`, with a limit of 3 hours instead of 30 minutes): the subcommand runs as anarchy-core in the transient unit `anarchy-cli.service`. `tenant add`, `show` and `set` run the root helper instead (next rows), and `check` runs its live probe (`anarchy-provision probe`) first |
| `bin/anarchy-provision` (built by `make build`) | `/usr/local/lib/anarchy/` | the root helper: the only writer of Radicale's users file, the tenant list, the tenant files and the service and probe passwords |
| `systemd/anarchy-provision-.service.d/sandbox.conf` | `/etc/systemd/system/anarchy-provision-.service.d/` | the helper's sandbox in the transient units `anarchy-provision-<pid>.service`: root, network only to this host (Radicale), writes only `/etc/anarchy` and `/etc/radicale` (add your users file's directory if it is elsewhere); without it the helper refuses to run |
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
   `tmpfiles.d/anarchy.conf` with `systemd-tmpfiles --create`,
   `scripts/anarchyctl` and `systemd/anarchy-core.service`, then
   `systemctl daemon-reload`). Core refuses to run without the boot ID
   the unit passes since #28 (`Environment=ANARCHY_BOOT_ID=%b`).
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

The helper writes bcrypt lines into the users file and reaches Radicale on
this host only (`radicale.url` a loopback address). Radicale must check
bcrypt: `htpasswd_encryption = autodetect` (its default) or `bcrypt`, and
Python's `bcrypt` module (Debian: `python3-bcrypt`). Under `autodetect`
Radicale 3.5.3 checks bcrypt only if the users file held a bcrypt line when
it started, so make your own line with `htpasswd -B /etc/radicale/users
<you>` before you start it (or restart it once after). Otherwise every
`tenant add` fails its test login, puts the old users file back and says
why. The helper keeps a probe user `anarchy_probe` (its password in
`/etc/anarchy/credentials/probe`); leave its line alone.

## Adding a page

1. `anarchyctl tenant add <first-name>` adds the page and prints its name:
   the first name, a hyphen and 6 random characters (`anna-k7q2x9`). For
   a person who already has a Radicale account:
   `anarchyctl tenant add <first-name> --existing-user <user>`, and
   `--calendar <user>/<collection>` when the calendar that blocks slots is
   not `<user>/calendar`; then it prints two rules to put before rule 1 of
   the rights file (restart Radicale once). It refuses while Radicale's
   users file has a `svc_` line that is no tenant's service user, and when
   the live probe of the Radicale rights fails.
   Then it does the Radicale part: the users lines of the new account (not
   for an existing user, whose password stays) and of its service user
   `svc_<user>`, the account's first login and its `<user>/calendar`, the
   `<user>/bookings` collection, the service password in
   `/etc/anarchy/credentials/radicale/svc_<user>` (root only) and an empty
   settings file. A new account's password is printed **once**, at the
   end: hand it to the tenant. An existing user needs its busy calendar
   first. If a step fails (or the run is killed), the page stays in status
   `adding`; fix the cause and run
   `anarchyctl tenant add <name> --resume`, which does every step again
   (with new passwords).
2. The settings: copy `tenant.example.toml`, edit it, then
   `anarchyctl tenant set <name> < file`. It checks the file as core loads
   it and writes nothing when anything is wrong. Until then the page is off;
   without weekly hours it offers no slots. `anarchyctl tenant show <name>`
   says whether the settings load.
3. `anarchyctl check`.

Only the helper writes `/etc/anarchy/tenants.list` and the tenant files
(owner root, group anarchy-core, mode 0640); do not edit them by hand: core
refuses a tenant list that is not in the helper's exact form. A tenant file
whose name is not in the list has no page, and `anarchyctl check` names it.

**Pages made by hand before the tenant list (v0.2.0 and older)** have no
page now. Add each again with
`anarchyctl tenant add <first-name> --existing-user <old name>` (it
gives `svc_<old name>` a new password, in the users file and in its
credential), then
`anarchyctl tenant set <new name> < /etc/anarchy/tenants/<old name>.toml`
and remove the old file. The page gets a new name, so links in mails sent
before stop working; requests waiting in the api for the old name are
dropped.

## Per-IP limits

Off by default: every page then has its own rates and all pages share one
rate per route (design 3.18). To add a limit per client address (10 posts a
minute per IPv4 address or IPv6 /64, 30 per /48; design 3.15):

1. In `Caddyfile`, inside the `reverse_proxy unix//run/anarchy/api.sock`
   block, add `header_up X-Real-IP {remote_host}`. It replaces any value a
   client sent; a header the proxy only appends to would let a client pick
   its own address. Behind a TCP pass-through without PROXY protocol every
   client has the pass-through's address: leave the limits off there.
2. In `/etc/anarchy/anarchy.toml`, set `trusted_proxy = true` and
   `client_ip_header = "X-Real-IP"`, then `anarchyctl check`.

Core pushes both to the api with each page's data. A post without exactly
one plain address in that header then gets 400, so turn them on in the
proxy first. The api keeps the addresses only as salted hashes in memory.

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
