# shellcheck shell=bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Shared code of the private-word gate (design 7): the pre-push hook and the
# gh wrapper source this file. Nothing private lives in the repo: the word
# list, the expected identity and the signing key are read from
# ${ANARCHY_GATE_DIR:-$HOME/.config/anarchy}:
#   private-words  extended regexes, one per line, matched without case;
#                  empty lines and lines starting with # are ignored
#   identity       "Name <email>" per line; line 1 is the maintainer, more
#                  lines are other identities allowed to author or commit
#   signing-key    the fingerprint (40 hex digits) commits must be signed with
#   module         the Go module path (github.com/<account>/<repo>); kept here,
#                  not read from go.mod, so a branch cannot change it
# Each file must be a regular file of mode 600; the gate refuses otherwise.
#
# Besides the list, the maintainer's name parts and email and the GitHub
# account of the module path are private. Two exceptions, applied as exact
# strings before searching: the module path itself, and the copyright phrase
# "Copyright (C) <year>[-<year>] <maintainer name>".

GATE_DIR=${ANARCHY_GATE_DIR:-$HOME/.config/anarchy}

gate_die() {
	echo "gate: $*" >&2
	exit 1
}

# gate_file <name>: the path of a config file, after the checks above.
gate_file() {
	local f="$GATE_DIR/$1" mode
	[ -f "$f" ] && [ ! -L "$f" ] || gate_die "$f is missing (run scripts/setup-hooks.sh); refusing"
	[ -r "$f" ] || gate_die "$f is not readable; refusing"
	mode=$(stat -c %a "$f") || gate_die "cannot stat $f; refusing"
	[ "$mode" = 600 ] || gate_die "$f has mode $mode, want 600; refusing"
	printf '%s\n' "$f"
}

# gate_load: reads and checks the config; sets GATE_TMP, GATE_MODULE,
# GATE_NAME, GATE_KEY and GATE_IDENTITIES (one per line).
gate_load() {
	local words identity key modfile mod line part
	words=$(gate_file private-words) || exit 1
	identity=$(gate_file identity) || exit 1
	key=$(gate_file signing-key) || exit 1
	modfile=$(gate_file module) || exit 1

	GATE_TMP=$(mktemp -d)
	# shellcheck disable=SC2064 # expand now: the path is fixed
	trap "rm -rf '$GATE_TMP'" EXIT

	grep -v -E '^[[:space:]]*(#|$)' "$words" >"$GATE_TMP/regex" || true
	[ -s "$GATE_TMP/regex" ] || gate_die "$words holds no pattern; refusing"
	# grep exit status 2 means a broken pattern.
	local rc=0
	grep -q -E -f "$GATE_TMP/regex" /dev/null || rc=$?
	[ "$rc" -eq 1 ] || gate_die "$words holds an invalid pattern; refusing"

	GATE_IDENTITIES=$(grep -v -E '^[[:space:]]*$' "$identity" || true)
	[ -n "$GATE_IDENTITIES" ] || gate_die "$identity is empty; refusing"
	while IFS= read -r line; do
		[[ $line =~ ^[^\<\>]+\ \<[^\<\>[:space:]@]+@[^\<\>[:space:]]+\>$ ]] ||
			gate_die "$identity: a line is not 'Name <email>'; refusing"
	done <<<"$GATE_IDENTITIES"
	line=$(head -n 1 <<<"$GATE_IDENTITIES")
	GATE_NAME=${line% <*}
	local email=${line##*<}
	email=${email%>}

	GATE_KEY=$(tr -d ' \n' <"$key" | tr '[:lower:]' '[:upper:]')
	[[ $GATE_KEY =~ ^[0-9A-F]{40}$ ]] || gate_die "$key is not a 40-digit fingerprint; refusing"

	mod=$(tr -d ' \n' <"$modfile")
	[[ $mod =~ ^github\.com/[A-Za-z0-9-]+/[A-Za-z0-9._-]+$ ]] || gate_die "$modfile is not a github.com module path; refusing"
	GATE_MODULE=$mod

	# Fixed strings: account, name parts, email.
	{
		cut -d/ -f2 <<<"$mod"
		for part in $GATE_NAME; do
			[ "${#part}" -ge 2 ] && printf '%s\n' "$part"
		done
		printf '%s\n' "$email"
	} >"$GATE_TMP/fixed"
}

# gate_scan <label>: scans stdin; prints each hit as "<label>: <line>" (cut
# to 160 characters) to stderr. Returns 1 when something was found. NUL bytes
# are dropped first (so UTF-16 text in the ASCII range still matches) and
# zero-width and format characters are dropped, every input counts as text (grep -a: invalid UTF-8 or binary data never
# turn a hit into a "binary file matches" note). The exceptions are removed
# as exact bytes; the patterns run with grep -E -i, like the list was written
# for. A grep error refuses.
gate_scan() {
	local label=$1 orig="$GATE_TMP/scan-orig" norm="$GATE_TMP/scan-norm" nums line
	tr -d '\000' >"$orig"
	LC_ALL=C awk -v mod="$GATE_MODULE" -v name="$GATE_NAME" '
		function rmall(s, t,   i) {
			while ((i = index(s, t)) > 0) s = substr(s, 1, i - 1) substr(s, i + length(t))
			return s
		}
		function rmcopyright(s,   out, rest, tail, n) {
			out = ""; rest = s; n = length(name)
			while (match(rest, /Copyright \(C\) [0-9][0-9][0-9][0-9](-[0-9][0-9][0-9][0-9])? /)) {
				tail = substr(rest, RSTART + RLENGTH)
				if (substr(tail, 1, n) == name) {
					out = out substr(rest, 1, RSTART - 1)
					rest = substr(tail, n + 1)
				} else {
					out = out substr(rest, 1, RSTART + RLENGTH - 1)
					rest = tail
				}
			}
			return out rest
		}
		# Zero-width and format characters (U+00AD, U+200B-U+200F,
		# U+202A-U+202E, U+2060-U+2064, U+FEFF) must not split a word.
		{
			gsub(/\302\255|\342\200[\213-\217]|\342\200[\252-\256]|\342\201[\240-\244]|\357\273\277/, "")
			print rmcopyright(rmall($0, mod))
		}
	' "$orig" >"$norm"
	local rc mode
	: >"$GATE_TMP/scan-hits"
	for mode in -E -F; do
		rc=0
		if [ "$mode" = -E ]; then set -- "$GATE_TMP/regex"; else set -- "$GATE_TMP/fixed"; fi
		# A UTF-8 locale, so -i also folds non-ASCII letters.
		LC_ALL=C.UTF-8 grep -a -n -i "$mode" -f "$1" "$norm" >>"$GATE_TMP/scan-hits" || rc=$?
		[ "$rc" -le 1 ] || gate_die "grep failed while scanning; refusing"
	done
	nums=$(cut -d: -f1 "$GATE_TMP/scan-hits" | sort -n -u)
	[ -z "$nums" ] && return 0
	while IFS= read -r line; do
		printf '%s: %s\n' "$label" "$(sed -n "${line}p" "$orig")" | cut -c1-160 >&2
	done <<<"$nums"
	return 1
}

# gate_identity_ok <"Name <email>">: 0 when the identity is allowed.
gate_identity_ok() {
	grep -qxF -- "$1" <<<"$GATE_IDENTITIES"
}
