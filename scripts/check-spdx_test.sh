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
case_ vendor-skipped 0 web/_/vendor/lib.js "/*! lib v1 | MIT */"
case_ skip-list 0 notes.md "text" LICENSE "text" examples/LICENSE "text" go.mod "module m" go.sum "x" docs/logo.svg "<svg/>" internal/x/testdata/seed "x"
case_ makefile 1 Makefile "all:"
case_ yaml 1 .github/workflows/ci.yml "name: ci"
case_ dotfile 1 .gitignore "/bin/"
case_ unit-file 1 examples/systemd/anarchy-api.service "[Unit]"
case_ unit-file-mit 0 examples/systemd/anarchy-api.service "# SPDX-License-Identifier: MIT"
case_ no-extension 1 examples/Caddyfile "example.org"

if [ "$failures" -ne 0 ]; then
	exit 1
fi
echo "check-spdx: all tests passed"
