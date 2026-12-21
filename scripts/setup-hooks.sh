#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Installs the private-word gate (design 7) for this clone: links
# .git/hooks/pre-push to scripts/pre-push (an existing different hook is kept
# as pre-push.replaced-<time>) and creates the missing config files in
# ${ANARCHY_GATE_DIR:-$HOME/.config/anarchy} (dir 700, files 600):
#   identity     from git's user.name and user.email
#   signing-key  the full fingerprint of git's user.signingkey
#   private-words  a commented template; the gate refuses until it holds a pattern
# Existing config files are never changed.
set -euo pipefail

die() {
	echo "setup-hooks: $*" >&2
	exit 1
}

root=$(git rev-parse --show-toplevel) || die "not in a git work tree"
hooks=$(cd "$root" && git rev-parse --path-format=absolute --git-path hooks)
target="$root/scripts/pre-push"
[ -x "$target" ] || die "$target missing or not executable"
mkdir -p "$hooks"
link="$hooks/pre-push"
if [ -e "$link" ] || [ -L "$link" ]; then
	if [ "$(readlink -f "$link")" != "$(readlink -f "$target")" ]; then
		old="$link.replaced-$(date -u +%Y%m%dT%H%M%SZ)"
		mv "$link" "$old"
		echo "setup-hooks: kept the old hook as $old"
	fi
fi
ln -sfn "$target" "$link"
echo "setup-hooks: $link -> $target"

dir=${ANARCHY_GATE_DIR:-$HOME/.config/anarchy}
(umask 077 && mkdir -p "$dir")
chmod 700 "$dir"

# new_file <name> <content>: writes a config file of mode 600 unless it exists.
new_file() {
	local f="$dir/$1"
	if [ -e "$f" ]; then
		echo "setup-hooks: $f exists, left as it is"
		return
	fi
	(umask 077 && printf '%s\n' "$2" >"$f.tmp")
	mv "$f.tmp" "$f"
	echo "setup-hooks: wrote $f"
}

name=$(git config user.name || true)
email=$(git config user.email || true)
if [ -e "$dir/identity" ]; then
	new_file identity ""
else
	[ -n "$name" ] && [ -n "$email" ] || die "git user.name and user.email must be set"
	new_file identity "$name <$email>"
fi

if [ -e "$dir/signing-key" ]; then
	new_file signing-key ""
else
	key=$(git config user.signingkey || true)
	[ -n "$key" ] || die "git user.signingkey must be set"
	fpr=$(gpg --batch --with-colons --fingerprint -- "$key" 2>/dev/null | awk -F: '$1 == "fpr" { print $10; exit }')
	[[ $fpr =~ ^[0-9A-F]{40}$ ]] || die "cannot find the fingerprint of the signing key"
	new_file signing-key "$fpr"
fi

new_file private-words "# Private words: extended regexes, one per line, matched without case.
# The gate refuses to push until this file holds at least one pattern."

if [ "$(date +%z)" != +0000 ]; then
	echo "setup-hooks: commits must be made with TZ=UTC (the hook refuses other dates);"
	echo "             e.g. add 'export TZ=UTC' to the .envrc that covers this clone"
fi
