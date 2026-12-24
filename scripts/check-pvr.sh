#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Fails unless private vulnerability reporting is on for the repository
# (design 7). For a public repository the API answers without a token, but
# anonymous calls from shared CI runners hit the rate limit; so a token in
# GH_TOKEN (CI: the job's GITHUB_TOKEN, no permissions) is sent when set. The token
# goes to curl through a file, never on the command line.
# Usage: check-pvr.sh <owner/repo>
set -eu

[ $# -eq 1 ] || {
	echo "usage: check-pvr.sh <owner/repo>" >&2
	exit 2
}
case "$1" in
*[!A-Za-z0-9._/-]* | */*/* | /* | */) echo "check-pvr: bad repository name" >&2; exit 2 ;;
*/*) ;;
*) echo "check-pvr: bad repository name" >&2; exit 2 ;;
esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
umask 077
printf 'Accept: application/vnd.github+json\n' >"$tmp/req-headers"
if [ -n "${GH_TOKEN:-}" ]; then
	printf 'Authorization: Bearer %s\n' "$GH_TOKEN" >>"$tmp/req-headers"
fi
status=$(curl -sS --max-time 30 -H "@$tmp/req-headers" -D "$tmp/resp-headers" \
	-o "$tmp/body" -w '%{http_code}' \
	"https://api.github.com/repos/$1/private-vulnerability-reporting") || {
	echo "check-pvr: request failed" >&2
	exit 1
}
if [ "$status" != 200 ]; then
	remaining=$(tr -d '\r' <"$tmp/resp-headers" | sed -n 's/^x-ratelimit-remaining: *//Ip' | tail -n 1)
	printf 'check-pvr: HTTP %s (rate limit remaining: %s)\n' "$status" "${remaining:-unknown}" >&2
	exit 1
fi
if [ "$(tr -d ' \n' <"$tmp/body")" != '{"enabled":true}' ]; then
	echo "check-pvr: private vulnerability reporting is not on" >&2
	exit 1
fi
echo "check-pvr: on"
