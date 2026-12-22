#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Fails when a file lacks the right SPDX line in its first 5 lines: MIT
# under examples/, AGPL-3.0-or-later everywhere else. Every file is checked
# except the skip list below: prose, licence texts, Go module files, images,
# test data, vendored files (web/_/vendor/ keeps its own licences) and the
# web app's JSON records and notices file.
# Usage: check-spdx.sh [repo-dir]
set -eu

cd "${1:-.}"
fail=0
list=$(mktemp)
trap 'rm -f "$list"' EXIT
git ls-files -z --cached --others --exclude-standard >"$list"

while IFS= read -r f; do
	case "$f" in
	*.md | LICENSE | */LICENSE | go.mod | go.sum) continue ;;
	*.svg | *.png | *.jpg | *.ico) continue ;;
	testdata/* | */testdata/* | web/_/vendor/*) continue ;;
	web/vendor.json | web/_/build.json | web/_/licences.txt) continue ;; # JSON has no comments; licence texts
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
