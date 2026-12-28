#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Keeps the deployment examples honest (design 3.9, 3.11, 3.12, 9): the
# settings the design names are in the units and agree with each other;
# the systemd units parse with no unknown key and score at most 1.5 in
# systemd-analyze security (the root helper at most 1.9); the nft table loads; the rules check fails
# closed; another local user cannot connect to the sync port; core's
# network paths work without AF_UNIX; the Caddyfile is valid. A missing
# tool is skipped with a note, unless REQUIRE_TOOLS=1 (CI), then it fails.
# Usage: check-examples.sh
set -eu
cd "$(dirname "$0")/.."
ex=examples
failures=0
fail() {
	echo "check-examples: FAIL $*" >&2
	failures=$((failures + 1))
}
missing() {
	if [ "${REQUIRE_TOOLS:-0}" = 1 ]; then
		fail "$1 is not available"
	else
		echo "check-examples: skip ($1 not available)"
	fi
}

# The settings the design names, read from the files (no tool needed).
# key <file> <name>: every value of that key, one per line.
key() { sed -n "s/^$2=//p" "$ex/$1"; }
want() { # want <file> <name> <value>
	[ "$(key "$1" "$2")" = "$3" ] || fail "$1: want exactly $2=$3"
}
want systemd/anarchy-core.service TimeoutStartSec 70
want systemd/anarchy-core.service TimeoutStopSec 5
want systemd/anarchy-core.service Environment ANARCHY_BOOT_ID=%b
shared=systemd/anarchy-core.service.d/shared.conf
want $shared RestrictAddressFamilies "AF_INET AF_INET6"
want $shared ExecStartPre +/usr/local/lib/anarchy/anarchy-check-rules
want $shared User anarchy-core
# The CLI's transient unit takes the very same drop-in (design 3.13).
[ "$(readlink "$ex/systemd/anarchy-cli.service.d/shared.conf")" = ../anarchy-core.service.d/shared.conf ] ||
	fail "anarchy-cli.service.d/shared.conf must be a symlink to ../anarchy-core.service.d/shared.conf"
[ "$(ls -A "$ex/systemd/anarchy-cli.service.d")" = shared.conf ] && [ "$(ls -A "$ex/systemd/anarchy-core.service.d")" = shared.conf ] ||
	fail "the core and CLI drop-in directories must hold shared.conf only"
# The root helper's transient units (design 3.17): root, Radicale on this
# host only, writes only /etc/anarchy and Radicale's config directory, and
# the marker without which the helper refuses.
prov=systemd/anarchy-provision-.service.d/sandbox.conf
want $prov User root
want $prov ReadWritePaths "/etc/anarchy -/etc/radicale"
want $prov IPAddressDeny any
want $prov IPAddressAllow localhost
want $prov RestrictAddressFamilies "AF_INET AF_INET6"
want $prov Environment ANARCHY_UNIT=anarchy-provision
want $prov CapabilityBoundingSet "CAP_CHOWN CAP_DAC_READ_SEARCH"
# @privileged holds @chown: the helper must get it back (last), core must not.
[ "$(key $prov SystemCallFilter | tail -n 1)" = @chown ] || fail "$prov: the last SystemCallFilter= must be @chown"
! key $shared SystemCallFilter | grep -q chown || fail "$shared: core must not get @chown"
[ "$(ls -A "$ex/systemd/anarchy-provision-.service.d")" = sandbox.conf ] ||
	fail "the helper's drop-in directory must hold sandbox.conf only"
want systemd/anarchy-api.service RestrictAddressFamilies none
want systemd/anarchy-api.service PrivateNetwork yes
sync_port=$(key systemd/anarchy-sync.socket ListenStream | sed -n 's/^127\.0\.0\.1:\([0-9][0-9]*\)$/\1/p')
if [ -z "$sync_port" ] || [ "$sync_port" -ge 1024 ]; then
	fail "anarchy-sync.socket: want one ListenStream=127.0.0.1:<port below 1024>"
	sync_port=0
fi
want systemd/anarchy-sync.socket ExecStartPre "/usr/local/lib/anarchy/anarchy-check-rules $sync_port"
grep -Eq "^define sync_port = $sync_port( |\$)" "$ex/nft/anarchy.nft" || fail "nft sync_port is not $sync_port"
start=$(sed -n 's/^net\.ipv4\.ip_unprivileged_port_start = //p' "$ex/sysctl.d/anarchy.conf")
[ -n "$start" ] && [ "$start" -gt "$sync_port" ] || fail "sysctl: ip_unprivileged_port_start must be above $sync_port"
core_uid=$(awk '$1 == "u" && $2 == "anarchy-core" { print $3 }' "$ex/sysusers.d/anarchy.conf")
grep -Eq "^define core_uid += $core_uid( |\$)" "$ex/nft/anarchy.nft" || fail "nft core_uid is not anarchy-core's UID ($core_uid)"

# systemd: unknown keys and the security score, read with the drop-ins
# from an installed layout under a root of its own.
if command -v systemd-analyze >/dev/null; then
	root=$(mktemp -d)
	mkdir -p "$root/etc/systemd/system"
	cp -a "$ex/systemd/." "$root/etc/systemd/system/"
	# anarchyctl starts the helper as a transient unit: a stand-in with its
	# command line, so its drop-in is read and scored like the others.
	printf '[Service]\nType=exec\nExecStart=/usr/local/lib/anarchy/anarchy-provision\n' >"$root/etc/systemd/system/anarchy-provision-1.service"
	units="anarchy-provision-1.service"
	for u in "$ex"/systemd/*.service "$ex"/systemd/*.socket "$ex"/systemd/*.timer "$ex"/systemd/*.mount; do
		units="$units ${u##*/}"
	done
	# shellcheck disable=SC2086 # one unit name per word, none with a space
	out=$(systemd-analyze verify --root="$root" --man=no --generators=no $units 2>&1 || true)
	if printf '%s\n' "$out" | grep -E 'Unknown key|Unknown section|Failed to parse|Invalid|unknown lvalue'; then
		fail "systemd units do not parse cleanly"
	fi
	for u in "$ex"/systemd/*.service; do
		systemd-analyze security --offline=true --root="$root" --threshold=15 "$(basename "$u")" >/dev/null 2>&1 ||
			fail "$u: exposure above 1.5"
	done
	# The root helper alone may score up to 1.9 (maintainer, #26): root and
	# the loopback network to Radicale are what it is for.
	systemd-analyze security --offline=true --root="$root" --threshold=19 anarchy-provision-1.service >/dev/null 2>&1 ||
		fail "anarchy-provision-.service.d: exposure above 1.9"
	rm -rf "$root"
else
	missing systemd-analyze
fi

# nft: the table loads, and the check script fails closed. Run in a network
# namespace of its own (unprivileged with a user namespace, else with sudo).
ns=""
if unshare -rn true 2>/dev/null; then
	ns="unshare -rn"
elif sudo -n unshare -n true 2>/dev/null; then
	ns="sudo -n unshare -n"
fi
if [ -n "$ns" ] && command -v nft >/dev/null && command -v ip >/dev/null && command -v python3 >/dev/null; then
	$ns nft -c -f "$ex/nft/anarchy.nft" || fail "nft table does not load"
	check="$ex/scripts/anarchy-check-rules"
	# expect <want: 0|1> <name> <shell commands run in the namespace first>
	# The setup must leave a table loaded, else it exits 3 and fails the
	# check, so a broken sed or nft load never reads as "the check refused".
	expect() {
		got=0
		$ns sh -c "{ $3; } && nft list table inet anarchy >/dev/null || exit 3; $check 900" >/dev/null 2>&1 || got=$?
		[ "$got" = "$1" ] || fail "check-rules $2: exit $got, want $1"
	}
	expect 0 "with the table" "nft -f $ex/nft/anarchy.nft"
	got=0
	$ns sh -c "$check 900" >/dev/null 2>&1 || got=$?
	[ "$got" = 1 ] || fail "check-rules without the table: exit $got, want 1"
	expect 1 "without the core drop rule" "sed '/everything else/d' $ex/nft/anarchy.nft | nft -f -"
	expect 1 "without the sync-port rule" "sed '/dport \$sync_port drop/d' $ex/nft/anarchy.nft | nft -f -"
	expect 1 "with another sync port" "sed 's/^define sync_port = 900/define sync_port = 901/' $ex/nft/anarchy.nft | nft -f -"
	expect 1 "with unprivileged low ports" "nft -f $ex/nft/anarchy.nft && echo 800 >/proc/sys/net/ipv4/ip_unprivileged_port_start"
	# The sync port for real: this user (not anarchy-core) cannot connect;
	# with the table naming this user as core it can, so the test can fail.
	# Only the connect script's own answer counts: 0 connected, 1 timed
	# out; a failed setup (3) or any other error (2) fails the check.
	connect() { # connect <want: 0|1> <name> <table>
		got=0
		$ns sh -c "{ ip link set lo up && $3 | nft -f - && nft list table inet anarchy >/dev/null; } || exit 3; python3 -I scripts/check-sync-connect.py $sync_port" ||
			got=$?
		[ "$got" = "$1" ] || fail "sync port $2: exit $got, want $1"
	}
	connect 1 "for another user" "cat $ex/nft/anarchy.nft"
	connect 0 "for anarchy-core" "sed 's/^define core_uid  *= $core_uid/define core_uid = 0/' $ex/nft/anarchy.nft"
else
	missing "nft, ip and python3 in a network namespace"
fi

# anarchy-core without AF_UNIX (design 3.12): the resolver, TCP, the
# system roots and stdout work under the unit's address families. Run in a
# transient unit (the user's manager, else root's).
run=""
if systemd-run --user --pipe --wait -q true 2>/dev/null; then
	run="systemd-run --user"
elif sudo -n systemd-run --pipe --wait -q true 2>/dev/null; then
	run="sudo -n systemd-run"
fi
if [ -n "$run" ] && command -v go >/dev/null; then
	probe=$(mktemp)
	if CGO_ENABLED=0 go test -c -o "$probe" ./internal/mail; then
		chmod 0755 "$probe"
		# The probe must have run to its end (not skipped, not filtered
		# out): only then does it print its last line.
		out=$($run --pipe --wait -q -p "RestrictAddressFamilies=$(key $shared RestrictAddressFamilies)" \
			-E ANARCHY_SANDBOX_PROBE=1 "$probe" -test.run '^TestSandboxNoUnix$') || out=""
		printf '%s\n' "$out" | grep -qx 'sandbox probe: stdout works' ||
			fail "anarchy-core's network paths need more than its address families (or the probe did not run)"
	else
		fail "cannot build the sandbox probe"
	fi
	rm -f "$probe"
else
	missing "systemd-run and go"
fi

# Caddy: the file is valid, and on /api/* only the proxy's own headers
# come through, whatever a (fake, hostile) backend sends.
if command -v caddy >/dev/null; then
	caddy validate --config "$ex/caddy/Caddyfile" --adapter caddyfile >/dev/null 2>&1 || fail "Caddyfile is not valid"
	if command -v python3 >/dev/null; then
		python3 -I scripts/check-caddy-headers.py "$(command -v caddy)" "$ex/caddy/Caddyfile" web ||
			fail "the Caddyfile passes backend headers on /api/* or serves the wrong files"
	else
		missing python3
	fi
else
	missing caddy
fi

[ "$failures" -eq 0 ] || exit 1
echo "check-examples: ok"
