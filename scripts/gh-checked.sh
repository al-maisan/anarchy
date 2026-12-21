#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Runs the private-word check (design 7) on the text of a PR or issue before
# it goes to GitHub, then runs gh with the same arguments. Every argument is
# checked, and the contents of --body-file / -F files ("-" = stdin).
# Usage: gh-checked.sh {pr|issue} {create|edit|comment} [gh args...]
set -euo pipefail

# shellcheck source=scripts/gate-lib.sh
. "$(dirname "$(readlink -f "$0")")/gate-lib.sh"

case "${1:-} ${2:-}" in
"pr create" | "pr edit" | "pr comment" | "issue create" | "issue edit" | "issue comment") ;;
*)
	echo "usage: gh-checked.sh {pr|issue} {create|edit|comment} [gh args...]" >&2
	exit 2
	;;
esac
gate_load

args=("$@")
texts="$GATE_TMP/texts"
: >"$texts"
for ((i = 0; i < ${#args[@]}; i++)); do
	a=${args[i]}
	file=""
	case "$a" in
	--body-file | -F)
		((i + 1 < ${#args[@]})) || gate_die "$a needs a file"
		i=$((i + 1))
		file=${args[i]}
		;;
	--body-file=*) file=${a#--body-file=} ;;
	*) printf '%s\n' "$a" >>"$texts" ;;
	esac
	if [ -n "$file" ]; then
		if [ "$file" = - ]; then
			# Keep stdin in a file, so the checked text is the text gh sends.
			cat >"$GATE_TMP/stdin"
			file="$GATE_TMP/stdin"
			if [ "$a" = "${args[i]}" ]; then args[i]="--body-file=$file"; else args[i]=$file; fi
		fi
		[ -f "$file" ] && [ -r "$file" ] || gate_die "cannot read $file"
		cat -- "$file" >>"$texts"
		printf '\n' >>"$texts"
	fi
done

gate_scan "text" <"$texts" || gate_die "the text holds private words; nothing sent"
gh "${args[@]}"
