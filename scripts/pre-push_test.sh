#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests the pre-push gate and setup-hooks.sh with a throw-away keyring, git
# config, remote and identity; touches nothing outside a temp directory.
# Needs git and gpg; no network.
set -euo pipefail

src=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
export GNUPGHOME="$tmp/gnupg"
cleanup() {
	gpgconf --kill gpg-agent >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT
mkdir -m 700 "$GNUPGHOME"
export HOME="$tmp/home" GIT_CONFIG_GLOBAL="$tmp/gitconfig" GIT_CONFIG_NOSYSTEM=1 TZ=UTC
export ANARCHY_GATE_DIR="$tmp/gate"
unset GIT_AUTHOR_NAME GIT_AUTHOR_EMAIL GIT_AUTHOR_DATE GIT_COMMITTER_NAME GIT_COMMITTER_EMAIL GIT_COMMITTER_DATE
mkdir -p "$HOME"

name="Quill Zephyrson" email="qz@example.org"
genkey() {
	gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-gen-key "$1" ed25519 sign never 2>/dev/null
	gpg --batch --with-colons --fingerprint "$1" | awk -F: '$1 == "fpr" { print $10; exit }'
}
key=$(genkey "$name <$email>")
other_key=$(genkey "Other Person <other@example.org>")

git config --global user.name "$name"
git config --global user.email "$email"
git config --global user.signingkey "$key"
git config --global commit.gpgsign true
git config --global init.defaultBranch main
git config --global advice.detachedHead false

git init -q --bare "$tmp/remote.git"
work="$tmp/work"
git init -q "$work"
cd "$work"
mkdir scripts
cp "$src/gate-lib.sh" "$src/pre-push" "$src/setup-hooks.sh" scripts/
printf 'module github.com/example-acct/proj\n\ngo 1.27\n' >go.mod
git add -A
git commit -q -m "initial"
git remote add origin "$tmp/remote.git"

failures=0
fail() {
	printf 'FAIL %s\n' "$*" >&2
	failures=$((failures + 1))
}

# setup-hooks.sh: makes the config, keeps an old hook, is safe to run twice.
printf '#!/bin/sh\nexit 0\n' >.git/hooks/pre-push
chmod +x .git/hooks/pre-push
scripts/setup-hooks.sh >/dev/null
[ "$(readlink -f .git/hooks/pre-push)" = "$work/scripts/pre-push" ] || fail "setup: hook not linked"
ls .git/hooks/pre-push.replaced-* >/dev/null 2>&1 || fail "setup: old hook not kept"
[ "$(cat "$ANARCHY_GATE_DIR/identity")" = "$name <$email>" ] || fail "setup: identity"
[ "$(cat "$ANARCHY_GATE_DIR/signing-key")" = "$key" ] || fail "setup: signing-key"
for f in identity signing-key private-words; do
	[ "$(stat -c %a "$ANARCHY_GATE_DIR/$f")" = 600 ] || fail "setup: mode of $f"
done
[ "$(stat -c %a "$ANARCHY_GATE_DIR")" = 700 ] || fail "setup: mode of the config dir"
git push -q origin main 2>/dev/null && fail "setup: a word list without patterns must refuse"
printf '# test list\n\nsecret[- ]?word\n' >"$ANARCHY_GATE_DIR/private-words"
scripts/setup-hooks.sh >/dev/null
grep -q 'secret' "$ANARCHY_GATE_DIR/private-words" || fail "setup: overwrote the word list"

git push -q origin main 2>/dev/null || fail "first push of clean history"

# try <name> <want: pass|block> <commands...>: runs the commands on a new
# branch from main, then pushes it.
n=0
try() {
	local tname=$1 want=$2 got
	shift 2
	n=$((n + 1))
	git checkout -q -b "t$n" main
	"$@"
	if git push -q origin "t$n" 2>"$tmp/err"; then got=pass; else got=block; fi
	[ "$got" = "$want" ] || fail "$tname: $got, want $want ($(head -c 300 "$tmp/err"))"
	git checkout -q main
}
add() { # add <file> <content> [commit args...]
	local f=$1 c=$2
	shift 2
	mkdir -p "$(dirname "$f")"
	printf '%s\n' "$c" >"$f"
	git add -A
	git commit -q -m "change" "$@"
}

try clean pass add a.txt "hello"
try word-content block add a.txt "one secretword two"
try word-case block add a.txt "SecretWord"
try word-regex block add a.txt "secret-word"
try word-file-name block add docs/secretword.txt "hello"
try word-message block add a.txt "hello" -m "about secretword"
try word-trailer block add a.txt "hello" -m "x" -m "Co-authored-by: Secretword <s@example.org>"
try name-part block add a.txt "Zephyrson wrote this"
try email block add a.txt "write to qz@example.org"
try copyright pass add a.txt "Copyright (C) 2026 Quill Zephyrson"
try copyright-years pass add a.txt "Copyright (C) 2026-2027 Quill Zephyrson"
try copyright-and-word block add a.txt "Copyright (C) 2026 Quill Zephyrson secretword"
try copyright-and-name block add a.txt "Quill says hi. Copyright (C) 2026 Quill Zephyrson"
try copyright-other-name block add a.txt "Copyright (C) 2026 Quill"
try module-path pass add a.go "import \"github.com/example-acct/proj/internal/x\""
try module-path-and-word block add a.go "github.com/example-acct/proj secretword"
try account block add a.txt "see github.com/example-acct/other"
try account-in-message block add a.txt "hello" -m "for example-acct"
try binary-file block add b.bin "$(printf 'x\001\002secretword')"

wrong_author() { add a.txt "hello" --author "$name <wrong@example.org>"; }
try wrong-author block wrong_author
wrong_committer() { GIT_COMMITTER_EMAIL=wrong@example.org add a.txt "hello"; }
try wrong-committer block wrong_committer
second_identity() {
	printf '%s <%s>\nHelper Bot <bot@example.org>\n' "$name" "$email" >"$ANARCHY_GATE_DIR/identity"
	add a.txt "hello" --author "Helper Bot <bot@example.org>"
}
try second-identity pass second_identity
printf '%s <%s>\n' "$name" "$email" >"$ANARCHY_GATE_DIR/identity"
try unsigned block add a.txt "hello" --no-gpg-sign
try other-key block add a.txt "hello" -S"$other_key"
non_utc_author() { GIT_AUTHOR_DATE="2026-01-01T10:00:00+0300" add a.txt "hello"; }
try non-utc-author block non_utc_author
non_utc_committer() { GIT_COMMITTER_DATE="2026-01-01T10:00:00+0300" add a.txt "hello"; }
try non-utc-committer block non_utc_committer

merge_clean() {
	add a.txt "left"
	git checkout -q -b "m$n" main
	add b.txt "right"
	git checkout -q "t$n"
	git merge -q --no-edit "m$n"
}
try merge pass merge_clean
merge_word() {
	add a.txt "left"
	git checkout -q -b "mw$n" main
	add b.txt "secretword"
	git checkout -q "t$n"
	git merge -q --no-edit "mw$n"
}
try merge-with-word block merge_word

# Branch name; force push of a rewritten branch; deletion.
git checkout -q -b feature-secretword main
add a.txt "hello"
git push -q origin feature-secretword 2>/dev/null && fail "word in branch name"
git checkout -q -b rewrite main
add a.txt "hello"
git push -q origin rewrite 2>/dev/null || fail "rewrite: first push"
printf 'secretword\n' >a.txt
git add -A
git commit -q --amend -m "change"
git push -q -f origin rewrite 2>/dev/null && fail "force push of a rewritten commit"
git push -q origin --delete rewrite 2>/dev/null || fail "branch deletion"
git checkout -q main

# Tags: name, message, lightweight.
git tag -s -m "release" v1 2>/dev/null
git push -q origin v1 2>/dev/null || fail "signed tag"
git tag -s -m "about secretword" v2 2>/dev/null
git push -q origin v2 2>/dev/null && fail "word in tag message"
git tag v-secretword
git push -q origin v-secretword 2>/dev/null && fail "word in tag name"
GIT_COMMITTER_DATE="2026-01-01T10:00:00+0300" git tag -s -m "release" v3 2>/dev/null
git push -q origin v3 2>/dev/null && fail "non-UTC tag date"

# The configured key, but no good signature: the key expired after signing.
expired_key=$(genkey "Expired Key <exp@example.org>")
git checkout -q -b expired main
add a.txt "hello" -S"$expired_key"
gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-set-expire "$expired_key" seconds=1 2>/dev/null
sleep 2
printf '%s\n' "$expired_key" >"$ANARCHY_GATE_DIR/signing-key"
git push -q origin expired 2>/dev/null && fail "signature by an expired key"
printf '%s\n' "$key" >"$ANARCHY_GATE_DIR/signing-key"
git checkout -q main

# Config: missing, wrong mode, symlink, broken values.
git checkout -q -b cfg main
add a.txt "config tests"
config_case() { # config_case <name> <file> <action>
	cp -a "$ANARCHY_GATE_DIR" "$tmp/gate.bak"
	eval "$3"
	git push -q origin cfg 2>/dev/null && fail "config $1"
	rm -rf "$ANARCHY_GATE_DIR"
	mv "$tmp/gate.bak" "$ANARCHY_GATE_DIR"
}
for f in private-words identity signing-key; do
	config_case "missing $f" "$f" "rm \"\$ANARCHY_GATE_DIR/$f\""
	config_case "mode 644 $f" "$f" "chmod 644 \"\$ANARCHY_GATE_DIR/$f\""
	config_case "symlink $f" "$f" "mv \"\$ANARCHY_GATE_DIR/$f\" \"$tmp/$f.real\" && ln -s \"$tmp/$f.real\" \"\$ANARCHY_GATE_DIR/$f\""
done
config_case "bad identity" identity "printf 'no email here\n' >\"\$ANARCHY_GATE_DIR/identity\""
config_case "short key" signing-key "printf 'ABCD\n' >\"\$ANARCHY_GATE_DIR/signing-key\""
config_case "bad pattern" private-words "printf 'a[\n' >\"\$ANARCHY_GATE_DIR/private-words\""
config_case "missing dir" "" "rm -rf \"\$ANARCHY_GATE_DIR\""
mv go.mod go.mod.off
git push -q origin cfg 2>/dev/null && fail "no go.mod"
mv go.mod.off go.mod
git push -q origin cfg 2>/dev/null || fail "config restored"

[ "$failures" -eq 0 ] || exit 1
echo "pre-push: all tests passed"
