#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Sends one Telegram message (the deps workflow, design 7):
# telegram-send.sh <text>. Reads TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID from
# the environment and fails without them, so a missing secret shows as a
# failed job instead of a silent alert. The token never reaches the command
# line or the log; the text holds only public data (repository, run link).
# Tests: TELEGRAM_API=<base URL>.
set -eu

die() {
	echo "telegram-send: $*" >&2
	exit 1
}

[ $# -eq 1 ] && [ -n "$1" ] || die "usage: telegram-send.sh <text>"
token=${TELEGRAM_BOT_TOKEN:-}
chat=${TELEGRAM_CHAT_ID:-}
[ -n "$token" ] && [ -n "$chat" ] || die "TELEGRAM_BOT_TOKEN or TELEGRAM_CHAT_ID not set, no message sent"
# <digits>:<letters, digits, _ or ->, one colon.
id=${token%%:*}
key=${token#*:}
case "$token" in *:*) ;; *) die "TELEGRAM_BOT_TOKEN has the wrong format" ;; esac
case "$id" in '' | *[!0-9]*) die "TELEGRAM_BOT_TOKEN has the wrong format" ;; esac
case "$key" in '' | *[!A-Za-z0-9_-]*) die "TELEGRAM_BOT_TOKEN has the wrong format" ;; esac
# An optional minus, then digits.
case "${chat#-}" in '' | *[!0-9]*) die "TELEGRAM_CHAT_ID is not a numeric chat id" ;; esac
# Not cut: a cut in bytes could split a UTF-8 character. The texts are
# short; one over Telegram's 4096 characters fails the job (sending failed).
text=$1

api=${TELEGRAM_API:-https://api.telegram.org}
printf 'url = "%s/bot%s/sendMessage"\n' "$api" "$token" |
	curl -fsS --max-time 20 --retry 2 -o /dev/null -K - \
		--data-urlencode "chat_id=$chat" --data-urlencode "text=$text" \
		--data-urlencode "disable_web_page_preview=true" ||
	die "sending failed"
echo "telegram-send: sent"
