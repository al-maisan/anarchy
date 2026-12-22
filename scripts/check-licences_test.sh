#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests check-licences.sh with throw-away modules that depend on a local
# module under an allowed (MIT) and a not allowed (AGPL) licence.
# Needs network on the first run (go run downloads go-licenses).
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failures=0
printf 'all rights reserved\n' >"$tmp/no-licence"

# case_ <name> <licence file> <expected exit: 0|1> [<text the output must hold>]
case_() {
	dir="$tmp/$1"
	mkdir -p "$dir/app" "$dir/dep"
	cp "$2" "$dir/dep/LICENSE"
	printf 'module example.org/dep\n\ngo 1.27\n' >"$dir/dep/go.mod"
	printf 'package dep\n\n// X is used by app.\nconst X = 1\n' >"$dir/dep/dep.go"
	printf 'module example.org/app\n\ngo 1.27\n\nrequire example.org/dep v0.0.0\n\nreplace example.org/dep => ../dep\n' >"$dir/app/go.mod"
	printf 'package main\n\nimport "example.org/dep"\n\nfunc main() { _ = dep.X }\n' >"$dir/app/main.go"
	got=0
	"$root/scripts/check-licences.sh" "$dir/app" >"$dir/out" 2>&1 || got=$?
	[ "$got" -eq 0 ] || got=1
	if [ "$got" -ne "$3" ]; then
		printf 'FAIL %s: exit %s, want %s\n' "$1" "$got" "$3" >&2
		failures=$((failures + 1))
	elif [ $# -ge 4 ] && ! grep -qF -- "$4" "$dir/out"; then
		# A failed download or a crash must not pass as a rejection.
		printf 'FAIL %s: output lacks %s\n' "$1" "$4" >&2
		failures=$((failures + 1))
	fi
}

# The exception holds only for its exact version (local modules are v0.0.0).
LICENCE_EXCEPTIONS="example.org/dep@v0.0.0" case_ excepted-unknown "$tmp/no-licence" 0
LICENCE_EXCEPTIONS="example.org/dep@v1.2.3" case_ exception-other-version "$tmp/no-licence" 1 "the exception is for v1.2.3"
case_ allowed-mit "$root/examples/LICENSE" 0
case_ forbidden-agpl "$root/LICENSE" 1 "Not allowed license 'AGPL-3.0' found for library 'example.org/dep'"
printf 'all rights reserved\n' >"$tmp/unknown-licence"
case_ unknown "$tmp/unknown-licence" 1 "Did not find license for library 'example.org/dep'"

[ "$failures" -eq 0 ] || exit 1
echo "check-licences: all tests passed"
