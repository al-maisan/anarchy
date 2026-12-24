#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Integration tests against a throwaway Radicale (design 6): the version
# pinned in scripts/radicale/requirements.txt, the shipped rights file
# examples/radicale/rights, synthetic users with a random password, storage
# in a temp directory, listening on 127.0.0.1 only. Then runs the
# TestRadicale* tests of internal/caldav, internal/booking and cmd/anarchy
# (anarchy check) against it. CLI_SANDBOX=1 (CI only) then runs
# scripts/cli-sandbox-test.sh against the same Radicale.
#
# RADICALE_PYTHON=<python with radicale installed> uses that Radicale (it
# must be the pinned version); else a venv is made in the temp directory and
# the pinned wheels are installed with their hashes (needs network).
# RADICALE_PORT is the port (default: a free port picked at start, so runs
# in parallel do not meet). A port that already answers is refused, and the
# tests only start once this script's own Radicale answers its own login.
set -eu

cd "$(dirname "$0")/.."
repo=$(pwd)
port=${RADICALE_PORT:-}
req=scripts/radicale/requirements.txt
want=$(sed -n 's/^radicale==\([^ ]*\) .*/\1/p' "$req")
[ -n "$want" ] || { echo "radicale-test: no radicale pin in $req" >&2; exit 1; }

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
for u in anna-k7q2x9 ben-p3m8w2 op-r4t6y8 carl-m2n4b6 dora-h5j7k9 erik-q8w3e5 svc_anna-k7q2x9 svc_ben-p3m8w2 svc_carl-m2n4b6 svc_dora-h5j7k9 svc_erik-q8w3e5; do
	printf '%s:%s\n' "$u" "$pw"
done >"$tmp/users"
cat >"$tmp/config" <<EOF
[server]
hosts = 127.0.0.1:$port
[auth]
type = htpasswd
htpasswd_filename = $tmp/users
htpasswd_encryption = plain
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

ANARCHY_RADICALE_URL="http://127.0.0.1:$port" ANARCHY_RADICALE_PASSWORD="$pw" \
	go test -race -count=1 -v -run '^TestRadicale' ./internal/caldav/ ./internal/booking/ ./cmd/anarchy/
if [ "${CLI_SANDBOX:-0}" = 1 ]; then
	ANARCHY_RADICALE_URL="http://127.0.0.1:$port" ANARCHY_RADICALE_PASSWORD="$pw" scripts/cli-sandbox-test.sh
fi
