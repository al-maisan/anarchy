#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests gh-checked.sh with a fake gh and a throw-away config; no network.
set -euo pipefail

src=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export ANARCHY_GATE_DIR="$tmp/gate"
mkdir -m 700 "$ANARCHY_GATE_DIR"
(
	umask 077
	printf 'secret[- ]?word\n\\bzork\n' >"$ANARCHY_GATE_DIR/private-words"
	printf 'Quill Zephyrson <qz@example.org>\n' >"$ANARCHY_GATE_DIR/identity"
	printf '%s\n' 0123456789ABCDEF0123456789ABCDEF01234567 >"$ANARCHY_GATE_DIR/signing-key"
	printf 'github.com/example-acct/proj\n' >"$ANARCHY_GATE_DIR/module"
)
(cd "$src/.." && CGO_ENABLED=0 go build -o "$ANARCHY_GATE_DIR/hook/anarchy-gate" ./cmd/anarchy-gate)
git init -q "$tmp/repo"
cd "$tmp/repo"

# The fake gh records its arguments and the body file it was given.
mkdir "$tmp/bin"
cat >"$tmp/bin/gh" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$@" >"$tmp/gh-args"
for a in "\$@"; do case "\$a" in --body-file=*) cat "\${a#--body-file=}" >"$tmp/gh-body" ;; esac; done
prev=""
for a in "\$@"; do [ "\$prev" = --body-file ] && cat "\$a" >"$tmp/gh-body"; prev=\$a; done
exit "\${FAKE_GH_EXIT:-0}"
EOF
chmod +x "$tmp/bin/gh"
export PATH="$tmp/bin:$PATH"

failures=0
# run <name> <want: sent|refused|usage> [stdin text] -- <args...>
run() {
	local tname=$1 want=$2 input="" got rc=0
	shift 2
	if [ "$1" != -- ]; then
		input=$1
		shift
	fi
	shift
	rm -f "$tmp/gh-args" "$tmp/gh-body"
	printf '%s' "$input" | "$src/gh-checked.sh" "$@" >/dev/null 2>&1 || rc=$?
	if [ -f "$tmp/gh-args" ]; then got=sent; elif [ "$rc" -eq 2 ]; then got=usage; else got=refused; fi
	if [ "$got" != "$want" ]; then
		printf 'FAIL %s: %s, want %s\n' "$tname" "$got" "$want" >&2
		failures=$((failures + 1))
	fi
}

printf 'clean body\n' >"$tmp/clean.md"
printf 'body with SecretWord\n' >"$tmp/word.md"

run clean sent -- pr create --title "Add x" --body "Closes #3."
run word-title refused -- pr create --title "about secret word" --body "x"
run word-body refused -- issue create --title "x" --body "secretword"
run name refused -- pr comment 5 --body "thanks Zephyrson"
run email refused -- pr comment 5 --body "mail qz@example.org"
run account refused -- pr create --title "x" --body "see github.com/example-acct/other"
run module-path sent -- pr create --title "x" --body "https://github.com/example-acct/proj/pull/5"
run copyright-phrase sent -- pr create --title "x" --body "Copyright (C) 2026 Quill Zephyrson"
run copyright-and-name refused -- pr create --title "x" --body "Quill: Copyright (C) 2026 Quill Zephyrson"
run body-file-clean sent -- pr create --title "x" --body-file "$tmp/clean.md"
run body-file-word refused -- pr create --title "x" --body-file "$tmp/word.md"
run body-file-eq-word refused -- pr create --title "x" "--body-file=$tmp/word.md"
run short-flag-word refused -- issue create --title "x" -F "$tmp/word.md"
run stdin-word refused "has secretword" -- pr create --title "x" --body-file -
run stdin-clean sent "clean stdin" -- pr create --title "x" --body-file -
[ "$(cat "$tmp/gh-body" 2>/dev/null)" = "clean stdin" ] || {
	echo "FAIL stdin-clean: gh did not get the checked text" >&2
	failures=$((failures + 1))
}
run attached-F-word refused -- issue create --title "x" "-F$tmp/word.md"
run attached-F-eq-word refused -- issue create --title "x" "-F=$tmp/word.md"
run attached-F-clean sent -- issue create --title "x" "-F$tmp/clean.md"
run attached-b-word refused -- issue create -tx "-bsecretword"
run attached-tb-clean sent -- issue create -tx -bclean
run editor refused -- pr create --title "x" --body "y" --editor
run editor-short refused -- issue comment 5 -e
run web refused -- pr create --title "x" --body "y" --web
run web-eq-true refused -- pr create --title "x" --body "y" --web=true
run web-eq-1 refused -- pr create --title "x" --body "y" --web=1
run editor-eq-true refused -- pr create --title "x" --body "y" --editor=true
run web-short refused -- pr create --title "x" --body "y" -w
run grouped-editor refused -- pr create --title "x" --body "y" -de
run recover refused -- pr create --title "x" --body "y" --recover f.json
run create-no-body refused -- pr create --title "x"
run create-no-title refused -- issue create --body "y"
run create-fill sent -- pr create --fill
run comment-no-body refused -- pr comment 5
run edit-no-flag refused -- pr edit 5
run edit-label sent -- pr edit 5 --add-label docs
run missing-file refused -- pr create --title "x" --body-file "$tmp/none.md"
run flag-without-file refused -- pr create --title "x" --body-file
# A word-start pattern (\bzork) sees a joined short flag's value (#77).
run joined-b-anchored refused -- pr comment 5 -bzork
run joined-t-anchored refused -- issue create -tzork -b x
run joined-db-anchored refused -- pr create -t x -dbzork
run long-eq-anchored refused -- pr comment 5 --body=zork
run anchored-clean sent -- pr comment 5 -bpork
# Reviews, close comments and API calls go through the gate too.
run review-word refused -- pr review 5 --comment -b "secretword"
run review-joined refused -- pr review 5 -r -bzork
run review-file-word refused -- pr review 5 -c -F "$tmp/word.md"
run review-stdin-word refused "has secretword" -- pr review 5 -c --body-file -
run review-clean sent -- pr review 5 --comment -b "looks fine"
run review-approve sent -- pr review 5 --approve
run review-prompt refused -- pr review 5
run review-comment-no-body refused -- pr review 5 -c
run close-word refused -- pr close 5 -c "secretword"
run close-joined refused -- issue close 5 -czork
run close-clean sent -- issue close 5 -r completed
run api-field-word refused -- api repos/o/r/pulls/1/comments -f "body=secretword"
run api-field-joined refused -- api repos/o/r/pulls/1/comments "-fbody=zork x"
run api-at-file-word refused -- api repos/o/r/pulls/1/comments -F "body=@$tmp/word.md"
run api-at-file-long refused -- api repos/o/r/pulls/1/comments --field "body=@$tmp/word.md"
run api-at-stdin refused "secretword" -- api repos/o/r/pulls/1/comments -F "body=@-"
run api-input-word refused -- api repos/o/r/pulls/1/reviews --input "$tmp/word.md"
run api-input-eq-word refused -- api repos/o/r/pulls/1/reviews "--input=$tmp/word.md"
run api-input-stdin refused "secretword" -- api repos/o/r/pulls/1/reviews --input -
run api-missing-file refused -- api x -F "body=@$tmp/none.md"
run api-clean sent -- api repos/o/r/pulls/1/comments -f "body=fine" -F line=3
run api-get sent -- api repos/o/r
run release usage -- release create v1
# gh's own exit code is passed on.
rc=0
FAKE_GH_EXIT=7 "$src/gh-checked.sh" pr create --title "Add x" --body "y" >/dev/null 2>&1 || rc=$?
if [ "$rc" -ne 7 ]; then
	printf 'FAIL gh-exit-code: %s, want 7\n' "$rc" >&2
	failures=$((failures + 1))
fi
rm "$ANARCHY_GATE_DIR/private-words"
run missing-config refused -- pr create --title "x" --body "y"

[ "$failures" -eq 0 ] || exit 1
echo "gh-checked: all tests passed"
