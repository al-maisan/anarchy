#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Integration tests against a throwaway Radicale (design 6): the version
# RADICALE_VERSION (default 3.5.3; the one value to change to run the set
# against another version), installed from its pins with hashes in
# scripts/radicale/requirements-<version>.txt, the shipped rights file
# examples/radicale/rights, synthetic users with a random password, storage
# in a temp directory, listening on 127.0.0.1 only. Then runs the
# TestRadicale* tests of internal/caldav, internal/booking,
# internal/provision (the live probe) and cmd/anarchy (anarchy check) against it;
# with ANARCHY_RADICALE_PYTHON the probe tests also start Radicales of their
# own with wrong rights files. htpasswd_encryption is autodetect, and the
# operator's line is bcrypt from the start: Radicale 3.5.3 checks bcrypt
# lines under autodetect only when one was there at its start (else 500),
# and anarchy-provision writes bcrypt lines. CLI_SANDBOX=1 (GitHub-hosted
# CI only) keeps the users file in /etc/radicale/users, the one place the
# helper's sandbox may write, and then runs scripts/cli-sandbox-test.sh
# against the same Radicale.
#
# RADICALE_PYTHON=<python with radicale installed> uses that Radicale (it
# must be RADICALE_VERSION); else a venv is made in the temp directory and
# the pinned wheels are installed with their hashes (needs network).
# RADICALE_PORT is the port (default: a free port picked at start, so runs
# in parallel do not meet). A port that already answers is refused, and the
# tests only start once this script's own Radicale answers its own login.
set -eu

cd "$(dirname "$0")/.."
repo=$(pwd)
port=${RADICALE_PORT:-}
want=${RADICALE_VERSION:-3.5.3}
# A version only, so it cannot name another file.
printf '%s\n' "$want" | grep -Eqx '[0-9]+(\.[0-9]+){1,3}' || { echo "radicale-test: bad RADICALE_VERSION" >&2; exit 1; }
req=scripts/radicale/requirements-$want.txt
[ -f "$req" ] || { echo "radicale-test: no $req: add the pins of Radicale $want with their hashes" >&2; exit 1; }
[ "$(sed -n 's/^radicale==\([^ ]*\) .*/\1/p' "$req")" = "$want" ] || { echo "radicale-test: $req does not pin radicale==$want" >&2; exit 1; }

tmp=$(mktemp -d)
pid=
cleanup() {
	[ -z "$pid" ] || kill "$pid" 2>/dev/null || true
	[ -z "$pid" ] || wait "$pid" 2>/dev/null || true
	rm -rf "$tmp"
}
trap cleanup EXIT INT TERM

py=${RADICALE_PYTHON:-}
if [ -z "$py" ]; then
	python3 -m venv "$tmp/venv"
	"$tmp/venv/bin/pip" install --quiet --no-deps --require-hashes --only-binary=:all: -r "$req"
	py=$tmp/venv/bin/python
fi
got=$("$py" -c 'import radicale; print(radicale.VERSION)')
[ -n "$port" ] || port=$("$py" -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
case $port in *[!0-9]* | '') echo "radicale-test: bad port" >&2; exit 1 ;; esac
if curl -s -m 2 -o /dev/null "http://127.0.0.1:$port/"; then
	echo "radicale-test: something already answers on 127.0.0.1:$port" >&2
	exit 1
fi
[ "$got" = "$want" ] || { echo "radicale-test: Radicale $got, want $want" >&2; exit 1; }

pw=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
# The password goes to Python on stdin; cost 4 keeps the logins fast.
bc=$(printf '%s' "$pw" | "$py" -I -c 'import sys, bcrypt; print(bcrypt.hashpw(sys.stdin.buffer.read(), bcrypt.gensalt(4)).decode())')
# shellcheck disable=SC2016 # a literal bcrypt prefix
case $bc in '$2b$04$'*) ;; *) echo "radicale-test: no bcrypt hash (is the Python bcrypt module installed?)" >&2; exit 1 ;; esac
printf 'op-r4t6y8:%s\n' "$bc" >"$tmp/users"
for u in anna-k7q2x9 ben-p3m8w2 carl-m2n4b6 dora-h5j7k9 erik-q8w3e5 svc_anna-k7q2x9 svc_ben-p3m8w2 svc_carl-m2n4b6 svc_dora-h5j7k9 svc_erik-q8w3e5; do
	printf '%s:%s\n' "$u" "$pw"
done >>"$tmp/users"
users=$tmp/users
if [ "${CLI_SANDBOX:-0}" = 1 ]; then
	[ "${GITHUB_ACTIONS:-}" = true ] && [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] ||
		{ echo "radicale-test: CLI_SANDBOX changes the host: GitHub-hosted CI runners only" >&2; exit 1; }
	[ ! -e /etc/radicale ] || { echo "radicale-test: /etc/radicale exists" >&2; exit 1; }
	users=/etc/radicale/users
	# The runner's while the Go tests edit it, root's (as on a host) for
	# cli-sandbox-test.sh.
	sudo install -d -m 0755 -o "$(id -u)" -g "$(id -g)" /etc/radicale
	sudo install -m 0600 -o "$(id -u)" -g "$(id -g)" "$tmp/users" "$users"
fi
cat >"$tmp/config" <<EOF
[server]
hosts = 127.0.0.1:$port
[auth]
type = htpasswd
htpasswd_filename = $users
htpasswd_encryption = autodetect
[rights]
type = from_file
file = $repo/examples/radicale/rights
[storage]
filesystem_folder = $tmp/collections
[web]
type = none
[logging]
level = error
EOF

"$py" -m radicale --config "$tmp/config" &
pid=$!
# Ready means our own Radicale answers our own login: PROPFIND as a synthetic
# user must give 207. A foreign server answers 401 or something else, so it
# never counts; the password goes to curl on stdin, not in argv.
ready() {
	code=$(printf 'user = "anna-k7q2x9:%s"\n' "$pw" | curl -s -m 2 -K - -o /dev/null -w '%{http_code}' \
		-X PROPFIND -H 'Depth: 0' "http://127.0.0.1:$port/anna-k7q2x9/") || true
	[ "$code" = 207 ]
}
i=0
until ready; do
	i=$((i + 1))
	[ "$i" -lt 100 ] || { echo "radicale-test: Radicale did not start" >&2; exit 1; }
	kill -0 "$pid" 2>/dev/null || { echo "radicale-test: Radicale exited (port taken?)" >&2; exit 1; }
	sleep 0.2
done
echo "radicale-test: Radicale $got on 127.0.0.1:$port"

ANARCHY_RADICALE_URL="http://127.0.0.1:$port" ANARCHY_RADICALE_PASSWORD="$pw" ANARCHY_RADICALE_USERS="$users" \
	ANARCHY_RADICALE_STORAGE="$tmp/collections" ANARCHY_RADICALE_PYTHON="$py" go test -race -count=1 -v -run '^TestRadicale' ./internal/caldav/ ./internal/booking/ ./internal/provision/ ./cmd/anarchy/
if [ "${CLI_SANDBOX:-0}" = 1 ]; then
	sudo chown root:root /etc/radicale
	ANARCHY_RADICALE_URL="http://127.0.0.1:$port" ANARCHY_RADICALE_PASSWORD="$pw" ANARCHY_RADICALE_USERS="$users" scripts/cli-sandbox-test.sh
fi
