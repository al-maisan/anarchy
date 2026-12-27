#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# The CLI under the full sandbox (#22, design 3.13): installs the shipped
# examples on this host (users, directories, nft table, units with the
# shared drop-in, anarchyctl, a config and credentials for one synthetic
# tenant) and runs `anarchyctl check` as root against the Radicale of
# scripts/radicale-test.sh, which calls this with ANARCHY_RADICALE_URL,
# ANARCHY_RADICALE_PASSWORD and ANARCHY_RADICALE_USERS (/etc/radicale/users,
# the file that Radicale reads) set. Checks: tenant add (an existing
# Radicale user, and a new account whose printed password logs in), set
# and show run as the root helper in its sandbox; add writes the users
# lines (owner and mode kept), the bookings collection and the root-only
# passwords; the files are root's with group anarchy-core; an unknown svc_
# line and an out-of-range value are refused and write nothing; core can
# write neither the tenant list nor a tenant file; check runs the live
# probe first, fails when it fails, passes and leaves nothing in the
# bookings collection; tenant pause and resume set and clear the
# manual pause; migrate upgrades request files as v0.1.0 and v0.2.0 wrote
# them, its copies only in the copy place (design 3.5, #133); nothing in
# the state is root's; the binary run
# directly as root refuses and writes nothing; check fails closed without
# the nft table (so the drop-in is in force); anarchyctl refuses a
# non-root caller.
#
# It changes the host (/etc, /usr/local, systemd, nft) and needs sudo, so
# it runs only on a GitHub-hosted runner (GITHUB_ACTIONS=true and
# RUNNER_ENVIRONMENT=github-hosted) and never over an existing
# /etc/anarchy or /etc/nftables-anarchy.nft. Needs bin/anarchy (make build).
set -eu
cd "$(dirname "$0")/.."
fail() {
	echo "cli-sandbox-test: FAIL $*" >&2
	exit 1
}
[ "${GITHUB_ACTIONS:-}" = true ] && [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] ||
	fail "changes the host: GitHub-hosted CI runners only"
for p in /etc/anarchy /etc/nftables-anarchy.nft; do
	[ ! -e "$p" ] || fail "$p exists"
done
[ -x bin/anarchy ] && [ -x bin/anarchy-provision ] || fail "bin/anarchy or bin/anarchy-provision is missing (make build)"
url=${ANARCHY_RADICALE_URL:?} pw=${ANARCHY_RADICALE_PASSWORD:?} users=${ANARCHY_RADICALE_USERS:?}
[ "$users" = /etc/radicale/users ] || fail "want ANARCHY_RADICALE_USERS=/etc/radicale/users (the helper's sandbox writes only there)"
port=$(printf '%s\n' "$url" | sed -n 's|^http://127\.0\.0\.1:\([0-9][0-9]*\)$|\1|p')
[ -n "$port" ] || fail "want ANARCHY_RADICALE_URL=http://127.0.0.1:<port>"
tenant=erik-q8w3e5 # the Radicale user; synthetic, shares no collection with the Go tests
svc=svc_$tenant
ex=examples

# Radicale: the existing user makes its calendar (and home); the helper
# makes the bookings collection (design 3.17). Passwords go to curl on stdin.
dav() { # dav <user> <password> <method> <path> [curl args]: prints the HTTP code
	u=$1 p=$2 m=$3 c=$4
	shift 4
	printf 'user = "%s:%s"\n' "$u" "$p" | curl -s -m 10 -K - -o "$out" -w '%{http_code}' -X "$m" "$@" "$url/$c"
}
out=$(mktemp)
trap 'rm -f -- "$out"' EXIT
[ "$(dav "$tenant" "$pw" MKCALENDAR "$tenant/calendar/")" = 201 ] || fail "MKCALENDAR calendar"

# expect <exit> <stderr part> <what>: checks $code and $err.
expect() {
	[ "$code" = "$1" ] || fail "$3: exit $code, want $1: $err"
	printf '%s' "$err" | grep -qF "$2" || fail "$3: stderr lacks \"$2\": $err"
}

# root writes a file from stdin: put <mode> <owner:group> <path>
put() { sudo sh -c 'umask 077 && cat >"$3" && chown "$2" "$3" && chmod "$1" "$3"' _ "$1" "$2" "$3"; }
key() { head -c 32 /dev/urandom | put 0600 root:root "$1"; }

sudo systemd-sysusers "$ex/sysusers.d/anarchy.conf"
uid=$(id -u anarchy-core)
want_uid=$(sed -n 's/^define core_uid *= *\([0-9]*\).*/\1/p' "$ex/nft/anarchy.nft")
[ "$uid" = "$want_uid" ] || fail "anarchy-core has UID $uid, the nft table names $want_uid"
sudo systemd-tmpfiles --create "$ex/tmpfiles.d/anarchy.conf"
sudo install -m 0755 bin/anarchy /usr/local/bin/anarchy
sudo install -m 0755 "$ex/scripts/anarchyctl" /usr/local/sbin/anarchyctl
sudo install -D -m 0755 "$ex/scripts/anarchy-check-rules" /usr/local/lib/anarchy/anarchy-check-rules
sudo install -m 0755 bin/anarchy-provision /usr/local/lib/anarchy/anarchy-provision
sed "s/^define caldav_port = 5232\$/define caldav_port = $port/" "$ex/nft/anarchy.nft" | put 0644 root:root /etc/nftables-anarchy.nft
grep -q "^define caldav_port = $port\$" /etc/nftables-anarchy.nft || fail "nft: the Radicale port was not set"
# As on a host: nftables.service loads the table (the drop-in wants it).
printf '#!/usr/sbin/nft -f\ninclude "/etc/nftables-anarchy.nft"\n' | put 0644 root:root /etc/nftables.conf
# No restart: its ExecStop= flushes the whole ruleset. The table file is
# idempotent, so load it, then start the service (a no-op when active).
sudo nft -f /etc/nftables-anarchy.nft
sudo systemctl start nftables.service
sudo install -D -m 0644 "$ex/systemd/anarchy-core.service" /etc/systemd/system/anarchy-core.service
sudo install -D -m 0644 "$ex/systemd/anarchy-core.service.d/shared.conf" /etc/systemd/system/anarchy-core.service.d/shared.conf
sudo mkdir -p /etc/systemd/system/anarchy-cli.service.d
sudo ln -s ../anarchy-core.service.d/shared.conf /etc/systemd/system/anarchy-cli.service.d/shared.conf
sudo install -D -m 0644 "$ex/systemd/anarchy-provision-.service.d/sandbox.conf" /etc/systemd/system/anarchy-provision-.service.d/sandbox.conf
sudo systemctl daemon-reload

sed -e "s|^url = \"http://127.0.0.1:5232\"|url = \"$url\"|" -e 's|^# source_url = |source_url = |' "$ex/anarchy.toml" |
	put 0640 root:anarchy-core /etc/anarchy/anarchy.toml
sudo grep -q "^url = \"$url\"" /etc/anarchy/anarchy.toml || fail "config: the Radicale URL was not set"
key /etc/anarchy/credentials/master/1
key /etc/anarchy/credentials/nomail.key
key /etc/anarchy/credentials/sync.key
echo user | put 0600 root:root /etc/anarchy/credentials/smtp.user
head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n' | put 0600 root:root /etc/anarchy/credentials/smtp.password

# The tenants, as root through anarchyctl and the root helper (#25, #26),
# on the users file Radicale reads. Its Go-test lines (svc_ lines of no
# tenant among them) are replaced by the operator's bcrypt line, the
# existing user and one svc_ line of no tenant: add is refused with that
# rule and writes nothing, not even the probe user. Root rewrites the file
# in place, so it stays Radicale's user's 0600.
[ "$(stat -c '%U:%G %a' /etc/radicale)" = "root:root 755" ] || fail "/etc/radicale: $(stat -c '%U:%G %a' /etc/radicale), want root:root 755"
own=$(sudo stat -c '%U:%G %a' "$users")
op=$(sudo grep '^op-r4t6y8:' "$users")
setusers() { printf '%s\n' "$op" "$@" | sudo sh -c 'cat >"$1"' _ "$users"; }
setusers "$tenant:$pw" 'svc_ghost:x'
before=$(sudo sha256sum "$users")
code=0
err=$(sudo /usr/local/sbin/anarchyctl tenant add erik --existing-user "$tenant" 2>&1) || code=$?
expect 1 'login "svc_ghost" starts with svc_ but is not the service user of a tenant' "tenant add with an unknown svc_ line"
! sudo test -e /etc/anarchy/tenants.list || fail "a refused tenant add wrote the tenant list"
[ -z "$(sudo find /etc/anarchy/tenants /etc/anarchy/credentials -type f ! -path '*/master/*' ! -name '*.key' ! -name 'smtp.*')" ] || fail "a refused tenant add wrote a file"
[ "$before" = "$(sudo sha256sum "$users")" ] || fail "a refused tenant add changed the users file"
setusers "$tenant:$pw"
log=$(sudo /usr/local/sbin/anarchyctl tenant add erik --existing-user "$tenant" 2>&1) || fail "tenant add: $log"
name=$(printf '%s\n' "$log" | sed -n 's/^anarchy-provision: tenant \(erik-[a-z0-9]\{6\}\) added; .*/\1/p')
[ -n "$name" ] || fail "tenant add printed no name: $log"
printf '%s\n' "$log" | grep -qxF "  Radicale user: $tenant (existing, its password unchanged); service user $svc made" || fail "tenant add: $log"
# A new account: its password is printed once and logs in; its calendar
# is there.
log=$(sudo /usr/local/sbin/anarchyctl tenant add nora 2>&1) || fail "tenant add (new account): $log"
nora=$(printf '%s\n' "$log" | sed -n 's/^anarchy-provision: tenant \(nora-[a-z0-9]\{6\}\) added; .*/\1/p')
npw=$(printf '%s\n' "$log" | sed -n "s/^  Radicale user: $nora, password (shown only now; hand it to the tenant): \([A-Za-z0-9]\{32\}\)\$/\1/p")
[ -n "$nora" ] && [ -n "$npw" ] || fail "tenant add (new account) printed no name or password: $log"
[ "$(dav "$nora" "$npw" PROPFIND "$nora/calendar/" -H 'Depth: 0')" = 207 ] || fail "the new account cannot read its calendar"
[ "$(dav "$nora" x PROPFIND "$nora/calendar/" -H 'Depth: 0')" = 401 ] || fail "the new account logs in with a wrong password"
# The users file: same owner and mode, bcrypt lines of the helper, the
# existing user's line as it was, no copy left behind.
[ "$(sudo stat -c '%U:%G %a' "$users")" = "$own" ] || fail "users file: $(sudo stat -c '%U:%G %a' "$users"), was $own"
for u in "$svc" "$nora" "svc_$nora" anarchy_probe; do
	sudo grep -q "^$u:\\\$2a\\\$10\\\$" "$users" || fail "users file: no bcrypt line of $u"
done
sudo grep -qxF "$tenant:$pw" "$users" || fail "users file: the existing user's line changed"
[ "$(sudo find /etc/radicale -mindepth 1)" = "$users" ] || fail "/etc/radicale holds more than the users file: $(sudo find /etc/radicale)"
for f in "/etc/anarchy/credentials/radicale/$svc" "/etc/anarchy/credentials/radicale/svc_$nora" /etc/anarchy/credentials/probe; do
	[ "$(sudo stat -c '%U:%G %a' "$f")" = "root:root 600" ] || fail "$f: $(sudo stat -c '%U:%G %a' "$f")"
done
spw=$(sudo cat "/etc/anarchy/credentials/radicale/$svc")
[ "$(dav "$svc" "$spw" PROPFIND "$tenant/bookings/" -H 'Depth: 0')" = 207 ] || fail "the helper made no bookings collection"
for f in /etc/anarchy/tenants.list "/etc/anarchy/tenants/$name.toml" "/etc/anarchy/tenants/$nora.toml"; do
	[ "$(sudo stat -c '%U:%G %a' "$f")" = "root:anarchy-core 640" ] || fail "$f: $(sudo stat -c '%U:%G %a' "$f")"
done
# shellcheck disable=SC2024 # the example is the runner's; sudo passes stdin on
log=$(sudo /usr/local/sbin/anarchyctl tenant set "$name" <"$ex/tenant.example.toml" 2>&1) || fail "tenant set: $log"
printf '%s\n' "$log" | grep -qF "tenant $name: settings written" || fail "tenant set: $log"
sudo cmp -s "$ex/tenant.example.toml" "/etc/anarchy/tenants/$name.toml" || fail "tenant set: the file is not what was given"
# shellcheck disable=SC2024 # the example is the runner's; sudo passes stdin on
log=$(sudo /usr/local/sbin/anarchyctl tenant set "$nora" <"$ex/tenant.example.toml" 2>&1) || fail "tenant set (new account): $log"
code=0
err=$({ echo 'slot_length = "7m"' && cat "$ex/tenant.example.toml"; } | sudo /usr/local/sbin/anarchyctl tenant set "$name" 2>&1) || code=$?
expect 1 'slot_length: 7m0s is outside' "tenant set with an out-of-range value"
sudo cmp -s "$ex/tenant.example.toml" "/etc/anarchy/tenants/$name.toml" || fail "a refused tenant set changed the file"
log=$(sudo /usr/local/sbin/anarchyctl tenant show "$name" 2>&1) || fail "tenant show: $log"
printf '%s\n' "$log" | grep -qx '  status: active' || fail "tenant show: $log"
printf '%s\n' "$log" | grep -qx "  Radicale user: $tenant, existing (account_managed: no)" || fail "tenant show: $log"
printf '%s\n' "$log" | grep -qx '  settings: ok' || fail "tenant show: $log"
# Core cannot write the tenant list or a tenant file: not in its sandbox
# (the CLI unit has core's drop-in), and not as its user outside it.
sums=$(sudo sha256sum /etc/anarchy/tenants.list "/etc/anarchy/tenants/$name.toml")
# shellcheck disable=SC2016 # $f is the inner shell's
try='for f in /etc/anarchy/tenants.list /etc/anarchy/tenants/'"$name"'.toml /etc/anarchy/tenants/new-a1b2c3.toml; do
	if (echo x >>"$f") 2>/dev/null; then echo "wrote $f"; fi
done
if mv /etc/anarchy/tenants.list /etc/anarchy/tenants.old 2>/dev/null; then echo "moved the list"; fi'
out1=$(sudo systemd-run --unit=anarchy-cli --service-type=exec --quiet --wait --pipe --collect -- /bin/sh -c "$try" 2>&1) || fail "the sandboxed write test did not run: $out1"
out2=$(sudo -u anarchy-core /bin/sh -c "$try" 2>&1) || fail "the write test as anarchy-core did not run: $out2"
[ -z "$out1$out2" ] || fail "core wrote: $out1 $out2"
[ "$sums" = "$(sudo sha256sum /etc/anarchy/tenants.list "/etc/anarchy/tenants/$name.toml")" ] || fail "a tenant file changed"
! sudo test -e /etc/anarchy/tenants/new-a1b2c3.toml || fail "core made a tenant file"
echo "cli-sandbox-test: tenant add (existing user and new account), set and show under the helper's sandbox; core cannot write them"

# check, as root through anarchyctl: the live probe first, then anarchy
# check; twice (the second run finds the first one's state); the bookings
# collection holds nothing afterwards.
for i in 1 2; do
	log=$(sudo /usr/local/sbin/anarchyctl check 2>&1) || fail "check run $i: $log"
	printf '%s\n' "$log" | grep -qx 'anarchy-provision: live probe: ok' || fail "check run $i: $log"
	printf '%s\n' "$log" | grep -qx "anarchy check: tenant $name: ok" || fail "check run $i: $log"
	printf '%s\n' "$log" | grep -qx 'anarchy check: ok (2 tenants)' || fail "check run $i: $log"
done
echo "cli-sandbox-test: check passed twice under the sandbox"
# A failing probe fails check before anarchy check runs: here a service
# user without its password.
sudo mv "/etc/anarchy/credentials/radicale/$svc" /etc/anarchy/credentials/svc.saved
code=0
err=$(sudo /usr/local/sbin/anarchyctl check 2>&1) || code=$?
sudo mv /etc/anarchy/credentials/svc.saved "/etc/anarchy/credentials/radicale/$svc"
expect 1 "live probe: tenant $name: service password" "check with a failing probe"
! printf '%s' "$err" | grep -qF 'anarchy check:' || fail "check ran anarchy check after a failed probe: $err"
[ "$(dav "$svc" "$spw" PROPFIND "$tenant/bookings/" -H 'Depth: 1')" = 207 ] || fail "PROPFIND bookings"
n=$(grep -o '<[A-Za-z]*:*response>' "$out" | wc -l)
[ "$n" -eq 1 ] || fail "bookings holds $n entries after check, want only the collection"

# tenant pause and resume, as root through anarchyctl: core.json is
# anarchy-core's (checked below) and holds the manual pause until resume.
cj=/var/lib/anarchy/tenants/$name/core.json
log=$(sudo /usr/local/sbin/anarchyctl tenant pause "$name" 2>&1) || fail "tenant pause: $log"
printf '%s\n' "$log" | grep -qF "tenant $name: paused (manual)" || fail "tenant pause: $log"
sudo grep -qF '"manual":true' "$cj" || fail "tenant pause: core.json holds no manual pause"
log=$(sudo /usr/local/sbin/anarchyctl tenant resume "$name" 2>&1) || fail "tenant resume: $log"
printf '%s\n' "$log" | grep -qF "tenant $name: manual pause cleared" || fail "tenant resume: $log"
if sudo grep -qF '"manual"' "$cj"; then fail "tenant resume: core.json still holds the pause"; fi

# migrate, as root through anarchyctl, on request files the v0.1.0 and
# v0.2.0 builds wrote (state version 1): a copy directory outside the copy
# place is refused with its rule and nothing changes; in it, every file is
# upgraded and its copy holds the old bytes; a second run finds them current.
req=/var/lib/anarchy/tenants/$name/requests
sudo install -d -m 0700 -o anarchy-core -g anarchy-core "$req"
fix=internal/booking/testdata/state-v1
nfix=$(find "$fix" -name '*.json' | wc -l)
[ "$nfix" -eq 5 ] || fail "want 5 state-v1 fixtures, have $nfix"
for f in "$fix"/*.json; do
	id=$(sed -n 's/^{"state_version":1,"id":"\([0-9a-f-]\{36\}\)".*/\1/p' "$f")
	[ -n "$id" ] || fail "fixture $f: no version-1 request ID"
	sudo install -m 0600 -o anarchy-core -g anarchy-core "$f" "$req/$id.json"
done
# at <version>: how many request files are at that version (the directory
# is anarchy-core's 0700, so root lists it, not this shell).
at() { sudo find "$req" -maxdepth 1 -name '*.json' -exec grep -l "^{\"state_version\":$1," {} + | wc -l; }
for to in /var/lib/anarchy-export/status/m /tmp/m "$req/m" /var/lib/anarchy-migrate/a/b /var/lib/anarchy-migrate; do
	code=0
	err=$(sudo /usr/local/sbin/anarchyctl migrate --copy-to "$to" 2>&1) || code=$?
	expect 1 'must be a new directory directly in /var/lib/anarchy-migrate' "migrate --copy-to $to"
done
! sudo test -e /var/lib/anarchy-export/status/m || fail "migrate wrote into the status export"
[ "$(at 1)" -eq 5 ] || fail "a refused migrate changed a request file"
# The copy place holds guest data: refused unless anarchy-core's and 0700.
for bad in owner mode; do
	case $bad in
	owner) sudo chown root:root /var/lib/anarchy-migrate ;;
	mode) sudo chmod 0750 /var/lib/anarchy-migrate ;;
	esac
	code=0
	err=$(sudo /usr/local/sbin/anarchyctl migrate --copy-to /var/lib/anarchy-migrate/m0 2>&1) || code=$?
	expect 1 'the copy place /var/lib/anarchy-migrate must be a directory of this user with mode 0700, not a symlink' "migrate with a copy place of the wrong $bad"
	sudo chown anarchy-core:anarchy-core /var/lib/anarchy-migrate
	sudo chmod 0700 /var/lib/anarchy-migrate
done
[ "$(at 1)" -eq 5 ] || fail "a refused migrate changed a request file"
log=$(sudo /usr/local/sbin/anarchyctl migrate --copy-to /var/lib/anarchy-migrate/m1 2>&1) || fail "migrate: $log"
printf '%s\n' "$log" | grep -qF "5 of 5 request files upgraded to state version 2" || fail "migrate: $log"
[ "$(at 2)" -eq 5 ] || fail "migrate: not every request file is at version 2"
for f in "$fix"/*.json; do
	id=$(sed -n 's/^{"state_version":1,"id":"\([0-9a-f-]\{36\}\)".*/\1/p' "$f")
	sudo cmp -s "$f" "/var/lib/anarchy-migrate/m1/$name/$id.json" || fail "migrate: the copy of $id is not the old file"
done
[ -z "$(sudo find /var/lib/anarchy-migrate ! -user anarchy-core)" ] || fail "a copy is not anarchy-core's"
[ "$(sudo stat -c %a /var/lib/anarchy-migrate)" = 700 ] || fail "the copy place is not 0700"
log=$(sudo /usr/local/sbin/anarchyctl migrate --copy-to /var/lib/anarchy-migrate/m2 2>&1) || fail "migrate again: $log"
printf '%s\n' "$log" | grep -qF "5 request files checked, all current (state version 2)" || fail "migrate again: $log"
! sudo test -e /var/lib/anarchy-migrate/m2 || fail "migrate again made a copy directory"
echo "cli-sandbox-test: migrate upgraded the v0.1.0 and v0.2.0 files under the sandbox"
[ -z "$(sudo find /var/lib/anarchy ! -user anarchy-core)" ] || fail "a file in the state is not anarchy-core's"
sudo find /var/lib/anarchy -user anarchy-core -name lock | grep -q . || fail "check took no lock in the state"

# nomail --remove of an address not on the list, on stdin through sudo and
# the unit, as root through anarchyctl: exit 1, no list created, the
# address not printed.
code=0
err=$(printf '%s\n' guest@example.net | sudo /usr/local/sbin/anarchyctl nomail --remove - 2>&1) || code=$?
expect 1 'not on the never-mail list; nothing changed' "nomail --remove of an unlisted address"
! printf '%s' "$err" | grep -qF 'guest@example.net' || fail "nomail --remove printed the address: $err"
! sudo test -e /var/lib/anarchy/nomail.json || fail "nomail --remove created nomail.json"

# The binary run directly as root refuses and writes nothing.
before=$(sudo find /var/lib/anarchy -printf '%p %s %T@\n' | sort)
code=0
err=$(sudo /usr/local/bin/anarchy check 2>&1) || code=$?
expect 3 'refusing to run as root' "anarchy check as root"
[ "$before" = "$(sudo find /var/lib/anarchy -printf '%p %s %T@\n' | sort)" ] || fail "root's refused run changed the state"

# Without the nft table the drop-in's rules check stops the unit: the CLI
# runs with the shared drop-in, and fails closed.
sudo nft delete table inet anarchy
code=0
err=$(sudo /usr/local/sbin/anarchyctl check 2>&1) || code=$?
expect 1 'nft table inet anarchy is not loaded' "check without the nft table"
sudo nft -f /etc/nftables-anarchy.nft

code=0
err=$(/usr/local/sbin/anarchyctl check 2>&1) || code=$?
expect 2 'run as root' "anarchyctl as a user"
echo "cli-sandbox-test: ok"
