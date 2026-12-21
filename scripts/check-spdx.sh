#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Fails when a source file lacks the right SPDX line in its first 5 lines:
# MIT under examples/, AGPL-3.0-or-later everywhere else. Vendored files
# (web/vendor/) keep their own licence banners and are skipped.
# Usage: check-spdx.sh [repo-dir]
set -eu

cd "${1:-.}"
fail=0
list=$(mktemp)
trap 'rm -f "$list"' EXIT
git ls-files -z --cached --others --exclude-standard >"$list"

while IFS= read -r f; do
	case "$f" in
	web/vendor/*) continue ;;
	*.go | *.sh | *.js | *.css | *.html | Makefile | */Makefile) ;;
	*) continue ;;
	esac
	[ -f "$f" ] || continue
	case "$f" in
	examples/*) want="MIT" ;;
	*) want="AGPL-3.0-or-later" ;;
	esac
	if ! head -n 5 -- "$f" | grep -Eq "SPDX-License-Identifier: ${want}([^A-Za-z0-9.+-]|\$)"; then
		printf 'missing or wrong SPDX line (want %s): %s\n' "$want" "$f" >&2
		fail=1
	fi
done <<LIST
$(tr '\0' '\n' <"$list")
LIST

exit "$fail"
