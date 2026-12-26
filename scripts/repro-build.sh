#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Builds HEAD twice, in two checkouts at different paths with separate build
# caches, and fails unless both binaries are byte-identical (design 7).
# Usage: repro-build.sh <version>
set -eu

[ $# -eq 1 ] || {
	echo "usage: repro-build.sh <version>" >&2
	exit 2
}
version=$1
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
cleanup() {
	git worktree remove --force "$tmp/a" 2>/dev/null || true
	git worktree remove --force "$tmp/b-other-path" 2>/dev/null || true
	rm -rf "$tmp"
}
trap cleanup EXIT

for d in a b-other-path; do
	git worktree add -q --detach "$tmp/$d" HEAD
	(cd "$tmp/$d" && GOCACHE="$tmp/cache-$d" GOFLAGS=-modcacherw make -s build VERSION="$version" >/dev/null)
done
for bin in anarchy anarchy-provision; do
	a=$(sha256sum <"$tmp/a/bin/$bin" | cut -d' ' -f1)
	b=$(sha256sum <"$tmp/b-other-path/bin/$bin" | cut -d' ' -f1)
	if [ "$a" != "$b" ]; then
		printf 'repro-build: %s differs: %s vs %s\n' "$bin" "$a" "$b" >&2
		exit 1
	fi
	printf 'repro-build: %s identical, sha256 %s\n' "$bin" "$a"
done
