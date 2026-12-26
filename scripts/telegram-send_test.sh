#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests for telegram-send.sh, against a stub curl on PATH: make test-scripts
set -u

dir=$(cd "$(dirname "$0")/.." && pwd)
fail=0
check() { # check <name> <want> <got>
	if [ "$2" = "$3" ]; then echo "ok   - $1"; else echo "FAIL - $1: want '$2', got '$3'"; fail=1; fi
}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# The stub records its arguments and the config read from stdin (-K -).
mkdir "$tmp/bin"
cat >"$tmp/bin/curl" <<EOF
#!/bin/sh
printf '%s\n' "\$@" >"$tmp/args"
cat >"$tmp/config"
exit \${STUB_EXIT:-0}
EOF
chmod +x "$tmp/bin/curl"

ts() { # ts <args...>; prints the exit code and the output
	out=$(PATH="$tmp/bin:$PATH" TELEGRAM_API=https://api.example "$dir/scripts/telegram-send.sh" "$@" 2>&1)
	echo "$? $out"
}

export TELEGRAM_BOT_TOKEN=123:abc_DEF-9 TELEGRAM_CHAT_ID=-1001
check "sent" "0 telegram-send: sent" "$(ts 'hi there')"
check "url via stdin" 'url = "https://api.example/bot123:abc_DEF-9/sendMessage"' "$(cat "$tmp/config")"
check "config from stdin (-K -)" "-K -" "$(grep -x -A1 -- '-K' "$tmp/args" | paste -sd' ')"
check "token not in args" "no" "$(grep -q 'abc_DEF' "$tmp/args" && echo yes || echo no)"
check "text in args" "text=hi there" "$(grep '^text=' "$tmp/args")"
check "chat in args" "chat_id=-1001" "$(grep '^chat_id=' "$tmp/args")"
check "positive chat id" "0 telegram-send: sent" "$(TELEGRAM_CHAT_ID=42 ts hi)"
check "no text" "1 telegram-send: usage: telegram-send.sh <text>" "$(ts)"
check "empty text" "1 telegram-send: usage: telegram-send.sh <text>" "$(ts '')"
check "two args" "1 telegram-send: usage: telegram-send.sh <text>" "$(ts a b)"
ts 'Grüße – ✓' >/dev/null
check "UTF-8 text unchanged" "text=Grüße – ✓" "$(grep '^text=' "$tmp/args")"
check "curl fails" "1 telegram-send: sending failed" "$(STUB_EXIT=22 ts hi)"
for bad in 'x y' 'abc' ':abc' '123:' '123:a"b' 'a1:b' '123:a/b' '1a:b' '9-:_' '123:a:b' ':' '123'; do
	check "bad token '$bad'" "1 telegram-send: TELEGRAM_BOT_TOKEN has the wrong format" "$(TELEGRAM_BOT_TOKEN=$bad ts hi)"
done
for bad in '@me' '-' '12a' '-1-2' '1 2' 'x'; do
	check "bad chat '$bad'" "1 telegram-send: TELEGRAM_CHAT_ID is not a numeric chat id" "$(TELEGRAM_CHAT_ID=$bad ts hi)"
done
rm -f "$tmp/args"
check "no token: fails" "1 telegram-send: TELEGRAM_BOT_TOKEN or TELEGRAM_CHAT_ID not set, no message sent" "$(TELEGRAM_BOT_TOKEN='' ts hi)"
check "no chat: fails" "1 telegram-send: TELEGRAM_BOT_TOKEN or TELEGRAM_CHAT_ID not set, no message sent" "$(TELEGRAM_CHAT_ID='' ts hi)"
check "no secrets: curl not run" "no" "$([ -e "$tmp/args" ] && echo yes || echo no)"
exit $fail
