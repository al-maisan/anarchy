#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Fails when Go has a newer patch release of the minor pinned by the
# `toolchain` line in go.mod, so the toolchain gets raised (design 7).
# deps.yml runs it every 6 hours.
# Tests: GO_MOD=<file>, GO_DL_JSON=<file with go.dev/dl/?mode=json output>.
set -eu
cd "$(dirname "$0")/.."

die() {
	echo "go-version-check: $*" >&2
	exit 1
}

have=$(sed -n 's/^toolchain go\([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)$/\1/p' "${GO_MOD:-go.mod}")
[ -n "$have" ] || die "no 'toolchain goMAJOR.MINOR.PATCH' line in go.mod"
minor=${have%.*}
if [ -n "${GO_DL_JSON:-}" ]; then
	json=$(cat "$GO_DL_JSON")
else
	json=$(curl -fsSL --max-time 30 'https://go.dev/dl/?mode=json') || die "cannot read the Go release list"
fi
printf '%s' "$json" | grep -qE '"version": *"go[0-9]' || die "no Go versions in the release list (format changed?)"
minor_re=$(printf '%s' "$minor" | sed 's/\./\\./g')
latest=$(printf '%s' "$json" | grep -oE "\"version\": *\"go${minor_re}\.[0-9]+\"" |
	grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | sort -V | tail -n 1) || true
[ -n "$latest" ] || die "go$minor is no longer supported: move the toolchain to a supported Go"
[ "$(printf '%s\n%s\n' "$have" "$latest" | sort -V | tail -n 1)" = "$have" ] ||
	die "go$latest is out: raise the toolchain in go.mod (go$have)"
echo "go-version-check: go$have is the latest go$minor"
