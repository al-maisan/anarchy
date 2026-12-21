#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests check-spdx.sh against throw-away git repositories.
set -eu

script="$(cd "$(dirname "$0")" && pwd)/check-spdx.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failures=0

# case <name> <expected exit: 0|1> <file> <content> [<file> <content> ...]
case_() {
	name=$1 want=$2
	shift 2
	dir="$tmp/$name"
	mkdir -p "$dir"
	git -C "$dir" init -q
	while [ $# -ge 2 ]; do
		mkdir -p "$dir/$(dirname "$1")"
		printf '%s\n' "$2" >"$dir/$1"
		shift 2
	done
	got=0
	"$script" "$dir" 2>/dev/null || got=$?
	if [ "$got" -ne "$want" ]; then
		printf 'FAIL %s: exit %s, want %s\n' "$name" "$got" "$want" >&2
		failures=$((failures + 1))
	fi
}

ok='// SPDX-License-Identifier: AGPL-3.0-or-later'
case_ good 0 a.go "$ok" "sub dir/b.sh" "#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later"
case_ missing 1 a.go "package a"
case_ missing-among-good 1 a.go "$ok" b.go "package b"
case_ wrong-licence 1 a.go "// SPDX-License-Identifier: MIT"
case_ prefix-only 1 a.go "// SPDX-License-Identifier: AGPL-3.0-or-laterX"
case_ too-late 1 a.go "1
2
3
4
5
$ok"
case_ examples-mit 0 examples/x.sh "# SPDX-License-Identifier: MIT"
case_ examples-agpl 1 examples/x.sh "# SPDX-License-Identifier: AGPL-3.0-or-later"
case_ vendor-skipped 0 web/vendor/lib.js "/*! lib v1 | MIT */"
case_ other-types-skipped 0 notes.md "text"
case_ makefile 1 Makefile "all:"

if [ "$failures" -ne 0 ]; then
	exit 1
fi
echo "check-spdx: all tests passed"
