#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Keeps the deployment examples honest (design 3.11): the systemd units
# parse with no unknown key and score at most 1.5 in systemd-analyze
# security; the nft table loads; the rules check fails closed; the
# Caddyfile is valid. A missing tool is skipped with a note, unless
# REQUIRE_TOOLS=1 (CI), then it fails.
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

# systemd: unknown keys and the security score.
if command -v systemd-analyze >/dev/null; then
	out=$(systemd-analyze verify --man=no --generators=no "$ex"/systemd/*.service "$ex"/systemd/*.socket \
		"$ex"/systemd/*.timer "$ex"/systemd/*.mount 2>&1 || true)
	if printf '%s\n' "$out" | grep -E 'Unknown key|Unknown section|Failed to parse|Invalid|unknown lvalue'; then
		fail "systemd units do not parse cleanly"
	fi
	for u in "$ex"/systemd/*.service; do
		systemd-analyze security --offline=true --threshold=15 "$u" >/dev/null 2>&1 ||
			fail "$u: exposure above 1.5"
	done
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
if [ -n "$ns" ] && command -v nft >/dev/null; then
	$ns nft -c -f "$ex/nft/anarchy.nft" || fail "nft table does not load"
	check="$ex/scripts/anarchy-check-rules"
	# expect <want: 0|1> <name> <shell commands run in the namespace first>
	expect() {
		got=0
		$ns sh -c "$3; $check 900" >/dev/null 2>&1 || got=1
		[ "$got" = "$1" ] || fail "check-rules $2: exit $got, want $1"
	}
	expect 0 "with the table" "nft -f $ex/nft/anarchy.nft"
	expect 1 "without the table" "true"
	expect 1 "without the core drop rule" "sed '/everything else/d' $ex/nft/anarchy.nft | nft -f -"
	expect 1 "without the sync-port rule" "sed '/dport \$sync_port drop/d' $ex/nft/anarchy.nft | nft -f -"
	expect 1 "with another sync port" "sed 's/^define sync_port = 900/define sync_port = 901/' $ex/nft/anarchy.nft | nft -f -"
	expect 1 "with unprivileged low ports" "nft -f $ex/nft/anarchy.nft && echo 800 >/proc/sys/net/ipv4/ip_unprivileged_port_start"
else
	missing "nft in a network namespace"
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
