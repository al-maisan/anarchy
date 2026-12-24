#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# The CLI under the full sandbox (#22, design 3.13): installs the shipped
# examples on this host (users, directories, nft table, units with the
# shared drop-in, anarchyctl, a config and credentials for one synthetic
# tenant) and runs `anarchyctl check` as root against the Radicale of
# scripts/radicale-test.sh, which calls this with ANARCHY_RADICALE_URL and
# ANARCHY_RADICALE_PASSWORD set. Checks: check passes and leaves nothing in
# the bookings collection; tenant pause and resume set and clear the
# manual pause; nothing in the state is root's; the binary run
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
[ -x bin/anarchy ] || fail "bin/anarchy is missing (make build)"
url=${ANARCHY_RADICALE_URL:?} pw=${ANARCHY_RADICALE_PASSWORD:?}
port=$(printf '%s\n' "$url" | sed -n 's|^http://127\.0\.0\.1:\([0-9][0-9]*\)$|\1|p')
[ -n "$port" ] || fail "want ANARCHY_RADICALE_URL=http://127.0.0.1:<port>"
tenant=erik-q8w3e5 # synthetic; shares no collection with the Go tests
svc=svc_$tenant
ex=examples

# Radicale: the tenant makes its calendar (and home), the service user its
# bookings collection (design 3.17). Passwords go to curl on stdin.
dav() { # dav <user> <method> <path> [curl args]: prints the HTTP code
	u=$1 m=$2 p=$3
	shift 3
	printf 'user = "%s:%s"\n' "$u" "$pw" | curl -s -m 10 -K - -o "$out" -w '%{http_code}' -X "$m" "$@" "$url/$p"
}
out=$(mktemp)
trap 'rm -f -- "$out"' EXIT
[ "$(dav "$tenant" MKCALENDAR "$tenant/calendar/")" = 201 ] || fail "MKCALENDAR calendar"
[ "$(dav "$svc" MKCALENDAR "$tenant/bookings/")" = 201 ] || fail "MKCALENDAR bookings"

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
sudo systemctl daemon-reload

sed -e "s|^url = \"http://127.0.0.1:5232\"|url = \"$url\"|" -e 's|^# source_url = |source_url = |' "$ex/anarchy.toml" |
	put 0640 root:anarchy-core /etc/anarchy/anarchy.toml
sudo grep -q "^url = \"$url\"" /etc/anarchy/anarchy.toml || fail "config: the Radicale URL was not set"
put 0640 root:anarchy-core "/etc/anarchy/tenants/$tenant.toml" <"$ex/tenant.example.toml"
key /etc/anarchy/credentials/master/1
key /etc/anarchy/credentials/nomail.key
key /etc/anarchy/credentials/sync.key
echo user | put 0600 root:root /etc/anarchy/credentials/smtp.user
head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n' | put 0600 root:root /etc/anarchy/credentials/smtp.password
printf '%s\n' "$pw" | put 0600 root:root "/etc/anarchy/credentials/radicale/$svc"

# check, as root through anarchyctl: twice (the second run finds the first
# one's state); the bookings collection holds nothing afterwards.
for i in 1 2; do
	log=$(sudo /usr/local/sbin/anarchyctl check 2>&1) || fail "check run $i: $log"
	printf '%s\n' "$log" | grep -qx "anarchy check: tenant $tenant: ok" || fail "check run $i: $log"
	printf '%s\n' "$log" | grep -qx 'anarchy check: ok (1 tenants)' || fail "check run $i: $log"
done
echo "cli-sandbox-test: check passed twice under the sandbox"
[ "$(dav "$svc" PROPFIND "$tenant/bookings/" -H 'Depth: 1')" = 207 ] || fail "PROPFIND bookings"
n=$(grep -o '<[A-Za-z]*:*response>' "$out" | wc -l)
[ "$n" -eq 1 ] || fail "bookings holds $n entries after check, want only the collection"

# tenant pause and resume, as root through anarchyctl: core.json is
# anarchy-core's (checked below) and holds the manual pause until resume.
cj=/var/lib/anarchy/tenants/$tenant/core.json
log=$(sudo /usr/local/sbin/anarchyctl tenant pause "$tenant" 2>&1) || fail "tenant pause: $log"
printf '%s\n' "$log" | grep -qF "tenant $tenant: paused (manual)" || fail "tenant pause: $log"
sudo grep -qF '"manual":true' "$cj" || fail "tenant pause: core.json holds no manual pause"
log=$(sudo /usr/local/sbin/anarchyctl tenant resume "$tenant" 2>&1) || fail "tenant resume: $log"
printf '%s\n' "$log" | grep -qF "tenant $tenant: manual pause cleared" || fail "tenant resume: $log"
if sudo grep -qF '"manual"' "$cj"; then fail "tenant resume: core.json still holds the pause"; fi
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
