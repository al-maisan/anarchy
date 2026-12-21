#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests the pre-push gate and setup-hooks.sh with a throw-away keyring, git
# config, remote and identity; touches nothing outside a temp directory.
# Needs git and gpg; no network.
set -euo pipefail

src=$(cd "$(dirname "$0")" && pwd)
# The gate is built from this repo, with the real Go caches (HOME changes below).
export ANARCHY_GATE_SRC="${src%/scripts}"
GOCACHE=$(go env GOCACHE) GOMODCACHE=$(go env GOMODCACHE) GOPATH=$(go env GOPATH)
export GOCACHE GOMODCACHE GOPATH
tmp=$(mktemp -d)
export GNUPGHOME="$tmp/gnupg"
cleanup() {
	gpgconf --kill gpg-agent >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT
mkdir -m 700 "$GNUPGHOME"
export HOME="$tmp/home" GIT_CONFIG_GLOBAL="$tmp/gitconfig" GIT_CONFIG_NOSYSTEM=1 TZ=UTC LC_ALL=C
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
cp "$src/setup-hooks.sh" scripts/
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
grep -qF "$ANARCHY_GATE_DIR/hook/anarchy-gate" .git/hooks/pre-push || fail "setup: hook does not run the installed gate"
[ -L .git/hooks/pre-push ] && fail "setup: hook is a symlink"
[ -x "$ANARCHY_GATE_DIR/hook/anarchy-gate" ] || fail "setup: gate not built"
[ "$(find .git/hooks -name "pre-push.replaced-*" | wc -l)" = 1 ] || fail "setup: old hook kept exactly once"
[ "$(cat "$ANARCHY_GATE_DIR/identity")" = "$name <$email>" ] || fail "setup: identity"
[ "$(cat "$ANARCHY_GATE_DIR/signing-key")" = "$key" ] || fail "setup: signing-key"
[ "$(cat "$ANARCHY_GATE_DIR/module")" = "github.com/example-acct/proj" ] || fail "setup: module"
for f in identity signing-key module private-words; do
	[ "$(stat -c %a "$ANARCHY_GATE_DIR/$f")" = 600 ] || fail "setup: mode of $f"
done
[ "$(stat -c %a "$ANARCHY_GATE_DIR")" = 700 ] || fail "setup: mode of the config dir"
git push -q origin main 2>/dev/null && fail "setup: a word list without patterns must refuse"
printf '# test list\n\nsecret[- ]?word\nschlüssel\nњива\n' >"$ANARCHY_GATE_DIR/private-words"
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
try plus-plus-line block add a.txt "++ secretword"
try minus-minus-line block add a.txt "-- secretword"
nul_byte() { printf 'a\000secretword\n' >n.bin && git add -A && git commit -q -m change; }
try nul-byte block nul_byte
bad_utf8() { printf '\377\376 secretword\n' >u.txt && git add -A && git commit -q -m change; }
try invalid-utf8 block bad_utf8
utf16() { printf 'secretword\n' | iconv -f UTF-8 -t UTF-16LE >w.txt && git add -A && git commit -q -m change; }
try utf16 block utf16
# Њ is 0A 04 in UTF-16LE: the 0x0A byte must not split the word.
utf16_lf() { printf 'hello\nЊива\n' | iconv -f UTF-8 -t UTF-16LE >w.txt && git add -A && git commit -q -m change; }
try utf16-letter-with-0a-byte block utf16_lf
utf16_be() { printf 'Њива\n' | iconv -f UTF-8 -t UTF-16BE >w.txt && git add -A && git commit -q -m change; }
try utf16be-cyrillic block utf16_be
try non-ascii-word block add a.txt "der SCHLÜSSEL"
try non-ascii-file-name block add "docs/schlüssel.txt" "hello"
empty_file() { mkdir -p docs && : >"docs/schlüssel" && git add -A && git commit -q -m change; }
try non-ascii-empty-file-name block empty_file
other_module() {
	printf 'module github.com/someone/else\n' >go.mod
	add a.txt "see example-acct"
}
try module-path-changed-in-branch block other_module
dirty_module() {
	add a.txt "see example-acct"
	printf 'module github.com/someone/else\n' >go.mod
}
try module-path-changed-in-work-tree block dirty_module
git checkout -q -- go.mod 2>/dev/null || true
no_gate_in_branch() { git rm -q -r scripts && git commit -q -m change && add a.txt "secretword"; }
try branch-without-the-gate block no_gate_in_branch

try zero-width-space block add a.txt "$(printf 'secret\342\200\213word')"
try soft-hyphen block add a.txt "$(printf 'secret\302\255word')"
try bom-inside block add a.txt "$(printf 'secret\357\273\277word')"
try lri-inside block add a.txt "$(printf 'secret\342\201\246word')"
try variation-selector block add a.txt "$(printf 'secret\357\270\217word')"
try mongolian-vs block add a.txt "$(printf 'secret\341\240\216word')"
try cgj-inside block add a.txt "$(printf 'secret\315\217word')"
try fullwidth block add a.txt "$(printf '\357\275\223\357\275\205\357\275\203\357\275\222\357\275\205\357\275\224word')"
try nfd-word block add a.txt "$(printf 'schlu\314\210ssel')"
# The user's diff settings must not hide anything.
gitlink() {
	git config diff.ignoreSubmodules all
	git update-index --add --cacheinfo "160000,$(git rev-parse main),secretword-sub"
	git commit -q -m "change"
}
try submodule-name-with-ignore-submodules block gitlink
git config --unset diff.ignoreSubmodules
noprefix() { git config diff.noprefix true && add a.txt "secretword"; }
try word-with-diff-noprefix block noprefix
git config --unset diff.noprefix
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
# Work commits on a branch may be unsigned; on main they may not.
try unsigned-on-branch pass add a.txt "hello" --no-gpg-sign
git checkout -q -b unsigned-main main
add a.txt "unsigned on main" --no-gpg-sign
git push -q origin unsigned-main:main 2>/dev/null && fail "unsigned commit pushed to main"
git push -q origin unsigned-main:refs/heads/main 2>/dev/null && fail "unsigned commit pushed to refs/heads/main"
# The same commit pushed to a branch first must still not reach main, nor
# get a signed tag.
git push -q origin unsigned-main 2>/dev/null || fail "unsigned commit to a branch"
git push -q origin unsigned-main:main 2>/dev/null && fail "unsigned commit reached main via a branch"
git tag -s -m "release" v-unsigned-target unsigned-main 2>/dev/null
git push -q origin v-unsigned-target 2>/dev/null && fail "signed tag on an unsigned branch commit"
git tag -d v-unsigned-target >/dev/null
[ "$(git rev-parse origin/main 2>/dev/null)" != "$(git rev-parse unsigned-main)" ] || fail "origin/main is the unsigned commit"
git checkout -q main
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

# Commits that another remote already has are still checked for this one;
# a push to a bare URL is refused.
git init -q --bare "$tmp/other.git"
git remote add other "$tmp/other.git"
git checkout -q -b via-other main
add a.txt "secretword"
git push -q --no-verify other via-other 2>/dev/null || fail "setup of the other remote"
git push -q origin via-other 2>/dev/null && fail "commit known only to another remote"
git checkout -q main
git push -q "$tmp/remote.git" main 2>/dev/null && fail "push to a bare URL"
git checkout -q -b push-url main
add a.txt "hello"
git config remote.origin.pushurl "$tmp/other.git"
git push -q origin push-url 2>/dev/null && fail "remote with another pushurl"
git config --unset remote.origin.pushurl
git config --add remote.origin.pushurl "$tmp/remote.git"
git config --add remote.origin.pushurl "$tmp/other.git"
git push -q origin push-url 2>/dev/null && fail "remote with two pushurls"
git config --unset-all remote.origin.pushurl
git push -q origin push-url 2>/dev/null || fail "push-url: plain remote again"
git checkout -q main

# Only commits and tags: a blob, a tree or a tag object pushed to another
# namespace would skip every check.
blob=$(printf 'secretword\n' | git hash-object -w --stdin)
git push -q origin "$blob:refs/misc/blob" 2>/dev/null && fail "blob pushed to refs/misc"
git push -q origin "$(git rev-parse 'main^{tree}'):refs/misc/tree" 2>/dev/null && fail "tree pushed to refs/misc"
git tag -s -m "about secretword" tag-for-misc main 2>/dev/null
git push -q origin "$(git rev-parse tag-for-misc):refs/misc/tag" 2>/dev/null && fail "tag object pushed to refs/misc"
git tag -d tag-for-misc >/dev/null
git push -q origin "main:refs/misc/commit" 2>/dev/null || fail "commit pushed to refs/misc"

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

# Tags: signed and clean passes; anything else is refused.
git tag -s -m "release" v1 2>/dev/null
git push -q origin v1 2>/dev/null || fail "signed tag"
git tag -s -m "about secretword" v2 2>/dev/null
git push -q origin v2 2>/dev/null && fail "word in tag message"
git tag -s -m "release" v-secretword 2>/dev/null
git push -q origin v-secretword 2>/dev/null && fail "word in tag name"
git tag v-light
git push -q origin v-light 2>/dev/null && fail "lightweight tag"
git tag -a -m "release" --no-sign v-unsigned 2>/dev/null
git push -q origin v-unsigned 2>/dev/null && fail "unsigned tag"
git tag -s -u "$other_key" -m "release" v-foreign 2>/dev/null
git push -q origin v-foreign 2>/dev/null && fail "tag signed by another key"
git tag -s -m "release" v-blob "$(git hash-object -w go.mod)" 2>/dev/null
git push -q origin v-blob 2>/dev/null && fail "tag of a blob"
printf 'release\n\n-----BEGIN PGP SIGNATURE-----\nsecretword\n' >"$tmp/fake-sig"
git tag -s -F "$tmp/fake-sig" v-fake-sig 2>/dev/null
git push -q origin v-fake-sig 2>/dev/null && fail "word after a fake signature header in a tag message"
git tag -s -m "inner secretword" inner 2>/dev/null
git tag -s -m "outer" v-nested inner 2>/dev/null
git push -q origin v-nested 2>/dev/null && fail "word in the inner tag of a nested tag"
GIT_COMMITTER_DATE="2026-01-01T10:00:00+0300" git tag -s -m "release" v3 2>/dev/null
git push -q origin v3 2>/dev/null && fail "non-UTC tag date"

# The configured key, but no good signature: the key expired after signing.
expired_key=$(genkey "Expired Key <exp@example.org>")
git checkout -q -b expired main
add a.txt "hello" -S"$expired_key"
git tag -s -u "$expired_key" -m "release" v-expired main 2>/dev/null
gpg --batch --quiet --pinentry-mode loopback --passphrase '' --quick-set-expire "$expired_key" seconds=1 2>/dev/null
sleep 2
printf '%s\n' "$expired_key" >"$ANARCHY_GATE_DIR/signing-key"
git push -q origin expired 2>/dev/null && fail "signature by an expired key"
git push -q origin v-expired 2>/dev/null && fail "tag signature by an expired key"
printf '%s\n' "$key" >"$ANARCHY_GATE_DIR/signing-key"
git checkout -q main

# Armor header lines in a signature carry unsigned free text: refused, also
# when clean.
k=0
for comment in "secretword" "hello"; do
	k=$((k + 1))
	printf 'comment %s\n' "$comment" >>"$GNUPGHOME/gpg.conf"
	git checkout -q -b "armor-$k" main
	add a.txt "hello"
	git tag -s -m "release" "v-armor-$k" main 2>/dev/null
	sed -i '/^comment /d' "$GNUPGHOME/gpg.conf"
	git push -q origin "armor-$k" 2>/dev/null && fail "commit signature with armor header ($comment)"
	git push -q origin "v-armor-$k" 2>/dev/null && fail "tag signature with armor header ($comment)"
	git checkout -q main
done

# signed_commit_with <header line>: a validly signed commit on main that
# carries one extra header; prints its id.
signed_commit_with() {
	local body sig now
	now="$(date +%s) +0000"
	body=$(printf 'tree %s\nparent %s\nauthor %s %s\ncommitter %s %s\n%s\n\nchange\n' \
		"$(git rev-parse 'main^{tree}')" "$(git rev-parse main)" "$name <$email>" "$now" "$name <$email>" "$now" "$1")
	sig=$(printf '%s\n' "$body" | gpg --batch --quiet -bsa -u "$key" 2>/dev/null | sed '1!s/^/ /')
	{
		printf '%s\n' "$body" | sed '/^$/,$d'
		printf 'gpgsig %s\n\n' "$sig"
		printf '%s\n' "$body" | sed '1,/^$/d'
	} | git hash-object -t commit -w --literally --stdin
}
# A second signature block (git ignores gpgsig-sha256 in a SHA-1 repo).
c=$(git cat-file commit "$(git rev-parse main)")
c2=$(printf '%s\n' "$c" | awk 'BEGIN { done = 0 } { print } /^ -----END PGP SIGNATURE-----$/ && !done { print "gpgsig-sha256 -----BEGIN PGP SIGNATURE-----"; print " "; print " secretwordAA"; print " -----END PGP SIGNATURE-----"; done = 1 }' |
	git hash-object -t commit -w --literally --stdin)
git update-ref refs/heads/second-sig "$c2"
git push -q origin second-sig 2>/dev/null && fail "commit with a second (gpgsig-sha256) signature block"
c=$(signed_commit_with "x-note hello")
[ "$(git log -1 --format=%G? "$c")" = G ] || fail "test setup: hand-made commit not validly signed"
git update-ref refs/heads/extra-header "$c"
git push -q origin extra-header 2>/dev/null && fail "commit with an extra header"
git update-ref refs/heads/merge-tag "$(signed_commit_with "mergetag object $(git rev-parse main)")"
git push -q origin merge-tag 2>/dev/null && fail "commit with a mergetag header"
k=0
for h in "encoding secretword" "encoding ISO-8859-1" " stray continuation" "parent 1234"; do
	k=$((k + 1))
	git update-ref "refs/heads/header-$k" "$(signed_commit_with "$h")"
	git push -q origin "header-$k" 2>/dev/null && fail "commit with header '$h'"
done

# Text after the END line of a signature is ignored by gpg (still a good
# signature), so it is unsigned: refused, also when clean.
git checkout -q -b after-end-base main
add a.txt "after end"
base=$(git rev-parse HEAD)
git checkout -q main
k=0
for extra in "secretword" "hello"; do
	k=$((k + 1))
	c=$(git cat-file commit "$base" | awk -v x=" $extra" '{ print } /^ -----END PGP SIGNATURE-----$/ { print x }' |
		git hash-object -t commit -w --literally --stdin)
	[ "$(git log -1 --format=%G? "$c")" = G ] || fail "test setup: commit with text after END not validly signed"
	git update-ref "refs/heads/after-end-$k" "$c"
	git push -q origin "after-end-$k" 2>/dev/null && fail "commit with '$extra' after the signature END line"
	t=$( {
		git cat-file tag v1
		printf '%s\n' "$extra"
	} | git hash-object -t tag -w --literally --stdin)
	git verify-tag "$t" 2>/dev/null || fail "test setup: tag with text after END not validly signed"
	git update-ref "refs/tags/v-after-end-$k" "$t"
	git push -q origin "v-after-end-$k" 2>/dev/null && fail "tag with '$extra' after the signature END line"
done

# gpg stops reading at the checksum line: text between it and END is
# unsigned. Base64-looking words are refused there too.
c=$(git cat-file commit "$base" | awk '/^ -----END PGP SIGNATURE-----$/ { print " secretwordAA" } { print }' |
	git hash-object -t commit -w --literally --stdin)
[ "$(git log -1 --format=%G? "$c")" = G ] || fail "test setup: commit with a line after the checksum not validly signed"
git update-ref refs/heads/after-cksum "$c"
git push -q origin after-cksum 2>/dev/null && fail "commit with a line after the signature checksum"
t=$(git cat-file tag v1 | awk '/^-----END PGP SIGNATURE-----$/ { print "secretwordAA" } { print }' |
	git hash-object -t tag -w --literally --stdin)
git verify-tag "$t" 2>/dev/null || fail "test setup: tag with a line after the checksum not validly signed"
git update-ref refs/tags/v-after-cksum "$t"
git push -q origin v-after-cksum 2>/dev/null && fail "tag with a line after the signature checksum"

# Signature subpackets with text (notation, policy URL, signer's user ID)
# are inside the signed data: refused, also when clean.
k=0
for opt in "sig-notation test@example.org=secretword" "sig-notation test@example.org=hello" \
	"sig-policy-url https://example.org/p" "sig-policy-url !https://example.org/critical" "sender $email"; do
	k=$((k + 1))
	printf '%s\n' "$opt" >>"$GNUPGHOME/gpg.conf"
	git checkout -q -b "subpkt-$k" main
	add a.txt "subpacket $k"
	git tag -s -m "release" "v-subpkt-$k" main 2>/dev/null
	sed -i '$d' "$GNUPGHOME/gpg.conf"
	git push -q origin "subpkt-$k" 2>/dev/null && fail "commit signature with '$opt'"
	git push -q origin "v-subpkt-$k" 2>/dev/null && fail "tag signature with '$opt'"
	git checkout -q main
done
git push -q origin v1 2>/dev/null || fail "plain signed tag after the subpacket tests"

# A BEGIN line at the end of the message must not hide the real signature
# block (with an armor header) from the check.
printf 'comment hello\n' >>"$GNUPGHOME/gpg.conf"
git checkout -q -b fake-begin main
add a.txt "hello" -m "change" -m "-----BEGIN PGP SIGNATURE-----"
sed -i '/^comment /d' "$GNUPGHOME/gpg.conf"
git push -q origin fake-begin 2>/dev/null && fail "BEGIN line in the message hides armor headers"
git checkout -q main

# A signed tag object whose inner name differs from the ref name.
tagbody=$(printf 'object %s\ntype commit\ntag secretword\ntagger %s %s +0000\n\nrelease\n' \
	"$(git rev-parse main)" "$name <$email>" "$(date +%s)")
t=$( {
	printf '%s\n' "$tagbody"
	printf '%s\n' "$tagbody" | gpg --batch --quiet -bsa -u "$key" 2>/dev/null
} | git mktag)
git update-ref refs/tags/v-objname "$t"
git push -q origin v-objname 2>/dev/null && fail "word in the tag object's name"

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
for f in private-words identity signing-key module; do
	config_case "missing $f" "$f" "rm \"\$ANARCHY_GATE_DIR/$f\""
	config_case "mode 644 $f" "$f" "chmod 644 \"\$ANARCHY_GATE_DIR/$f\""
	config_case "symlink $f" "$f" "mv \"\$ANARCHY_GATE_DIR/$f\" \"$tmp/$f.real\" && ln -s \"$tmp/$f.real\" \"\$ANARCHY_GATE_DIR/$f\""
done
config_case "bad identity" identity "printf 'no email here\n' >\"\$ANARCHY_GATE_DIR/identity\""
config_case "short key" signing-key "printf 'ABCD\n' >\"\$ANARCHY_GATE_DIR/signing-key\""
config_case "bad module" module "printf 'example.org/x\n' >\"\$ANARCHY_GATE_DIR/module\""
config_case "bad pattern" private-words "printf 'a[\n' >\"\$ANARCHY_GATE_DIR/private-words\""
config_case "missing dir" "" "rm -rf \"\$ANARCHY_GATE_DIR\""
git push -q origin cfg 2>/dev/null || fail "config restored"

[ "$failures" -eq 0 ] || exit 1
echo "pre-push: all tests passed"
