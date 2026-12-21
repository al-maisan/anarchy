#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Runs the private-word check (design 7) on the text of a PR or issue before
# it goes to GitHub, then runs gh with the same arguments. Every argument is
# checked, and the contents of --body-file / -F files ("-" = stdin). Text
# that would not pass through here is refused: the editor, the browser,
# --recover, and interactive prompts (create needs a title and a body,
# comment a body, edit at least one flag).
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
has_title=0 has_body=0 has_flag=0
# Short flags that take a value; any other short flag is a boolean group.
value_flags=aBbFHlmprTt
for ((i = 2; i < ${#args[@]}; i++)); do
	a=${args[i]}
	file=""
	case "$a" in
	--editor | --editor=* | --web | --web=* | --recover | --recover=*) gate_die "$a is not allowed: its text would skip the check" ;;
	--body-file | -F)
		((i + 1 < ${#args[@]})) || gate_die "$a needs a file"
		i=$((i + 1))
		file=${args[i]}
		;;
	--body-file=*) file=${a#--body-file=} ;;
	-F=*) file=${a#-F=} ;;
	-F?*) file=${a#-F} ;;
	--*) printf '%s\n' "$a" >>"$texts" ;;
	-?*)
		if [[ $value_flags != *"${a:1:1}"* ]] && [[ ${a:1} == *[ew]* ]]; then
			gate_die "$a is not allowed: the editor or the browser would skip the check"
		fi
		printf '%s\n' "$a" >>"$texts"
		;;
	*) printf '%s\n' "$a" >>"$texts" ;;
	esac
	case "$a" in
	-t | -t?* | --title | --title=* | --fill | --fill-first | --fill-verbose) has_title=1 ;;
	esac
	case "$a" in
	-b | -b?* | --body | --body=* | --body-file | --body-file=* | -F | -F?* | --fill | --fill-first | --fill-verbose) has_body=1 ;;
	esac
	case "$a" in -?*) has_flag=1 ;; esac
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
case "$2" in
create) [ "$has_title" = 1 ] && [ "$has_body" = 1 ] || gate_die "create needs a title and a body as flags (no prompts)" ;;
comment) [ "$has_body" = 1 ] || gate_die "comment needs a body as a flag (no editor)" ;;
edit) [ "$has_flag" = 1 ] || gate_die "edit needs at least one flag (no prompts)" ;;
esac

gate_scan "text" <"$texts" || gate_die "the text holds private words; nothing sent"
gh "${args[@]}"
