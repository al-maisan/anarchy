#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Installs the private-word gate (design 7) for this clone. It builds
# cmd/anarchy-gate into <config dir>/hook/ and writes .git/hooks/pre-push as
# a stub that runs that binary, so the hook does not depend on the
# checked-out branch (a branch can neither drop nor change it); run it again
# after the gate changed (the hook says when the sources differ). An
# existing different hook is kept as pre-push.replaced-<time>. It also
# creates the missing config files in ${ANARCHY_GATE_DIR:-$HOME/.config/anarchy}
# (dir 700, files 600):
#   identity       from git's user.name and user.email
#   signing-key    the full fingerprint of git's user.signingkey
#   module         the module path from go.mod (run setup on the main branch)
#   private-words  a commented template; the gate refuses until it holds a pattern
# Existing config files are never changed. ANARCHY_GATE_SRC (default: this
# clone) is where the gate is built from.
set -euo pipefail

die() {
	echo "setup-hooks: $*" >&2
	exit 1
}

root=$(git rev-parse --show-toplevel) || die "not in a git work tree"
src=${ANARCHY_GATE_SRC:-$root}
[ -d "$src/cmd/anarchy-gate" ] || die "$src/cmd/anarchy-gate is missing"

dir=${ANARCHY_GATE_DIR:-$HOME/.config/anarchy}
(umask 077 && mkdir -p "$dir/hook")
chmod 700 "$dir" "$dir/hook"
bin="$dir/hook/anarchy-gate"
(cd "$src" && CGO_ENABLED=0 go build -trimpath -o "$bin.tmp" ./cmd/anarchy-gate)
chmod 700 "$bin.tmp"
mv -f "$bin.tmp" "$bin"
(cd "$src" && git rev-parse HEAD:internal/gate HEAD:cmd/anarchy-gate) >"$dir/hook/source" 2>/dev/null || rm -f "$dir/hook/source"
echo "setup-hooks: built the gate into $bin"

hooks=$(cd "$root" && git rev-parse --path-format=absolute --git-path hooks)
mkdir -p "$hooks"
link="$hooks/pre-push"
# A stub, not a symlink: git skips a dangling hook silently, while the stub
# fails (and so refuses the push) when the installed gate is gone.
stub=$(printf '#!/bin/sh\n# Installed by scripts/setup-hooks.sh: runs the private-word gate.\nexec %q pre-push "$@"\n' "$bin")
if [ -e "$link" ] || [ -L "$link" ]; then
	if [ -L "$link" ] || [ "$(cat "$link")" != "$stub" ]; then
		old="$link.replaced-$(date -u +%Y%m%dT%H%M%SZ)"
		mv "$link" "$old"
		echo "setup-hooks: kept the old hook as $old"
	fi
fi
printf '%s\n' "$stub" >"$link.tmp"
chmod 755 "$link.tmp"
mv -f "$link.tmp" "$link"
echo "setup-hooks: $link runs $bin"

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

mod=$(sed -n 's/^module[[:space:]]\{1,\}\([^[:space:]]\{1,\}\)[[:space:]]*$/\1/p' "$root/go.mod" 2>/dev/null | head -n 1)
if [ -e "$dir/module" ]; then
	new_file module ""
else
	[[ $mod =~ ^github\.com/[A-Za-z0-9-]+/[A-Za-z0-9._-]+$ ]] || die "no github.com module path in go.mod"
	new_file module "$mod"
fi

new_file private-words "# Private words: extended regexes, one per line, matched without case.
# The gate refuses to push until this file holds at least one pattern."

if [ "$(date +%z)" != +0000 ]; then
	echo "setup-hooks: commits must be made with TZ=UTC (the hook refuses other dates);"
	echo "             e.g. add 'export TZ=UTC' to the .envrc that covers this clone"
fi
