#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests go-version-check.sh with fixed go.mod and release-list files; no network.
set -eu

script="$(cd "$(dirname "$0")" && pwd)/go-version-check.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failures=0
list='[{"version": "go1.28.1", "stable": true}, {"version": "go1.27.10", "stable": true}, {"version": "go1.27.9", "stable": true}]'

# case_ <name> <go.mod toolchain line> <release list> <expected exit: 0|1>
case_() {
	printf 'module example.org/m\n\ngo 1.27\n\n%s\n' "$2" >"$tmp/go.mod"
	printf '%s\n' "$3" >"$tmp/dl.json"
	got=0
	GO_MOD="$tmp/go.mod" GO_DL_JSON="$tmp/dl.json" "$script" >/dev/null 2>&1 || got=$?
	if [ "$got" -ne "$4" ]; then
		printf 'FAIL %s: exit %s, want %s\n' "$1" "$got" "$4" >&2
		failures=$((failures + 1))
	fi
}

case_ latest "toolchain go1.27.10" "$list" 0
case_ newer-patch "toolchain go1.27.9" "$list" 1
case_ sorts-numerically "toolchain go1.27.2" '[{"version": "go1.27.10"}]' 1
case_ newer-minor-only "toolchain go1.27.10" '[{"version": "go1.28.0"}, {"version": "go1.27.10"}]' 0
case_ minor-unsupported "toolchain go1.26.3" "$list" 1
case_ no-toolchain-line "" "$list" 1
case_ bad-toolchain-line "toolchain go1.27" "$list" 1
case_ list-format-changed "toolchain go1.27.10" '{"releases": []}' 1
case_ dots-not-wildcards "toolchain go1.2.1" '[{"version": "go1.2x5"}, {"version": "go1.2.1"}]' 0

[ "$failures" -eq 0 ] || exit 1
echo "go-version-check: all tests passed"
