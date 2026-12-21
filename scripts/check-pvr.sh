#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Fails unless private vulnerability reporting is on for the repository
# (design 7). The API answers without a token for a public repository.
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
answer=$(curl -fsS --max-time 30 -H 'Accept: application/vnd.github+json' \
	"https://api.github.com/repos/$1/private-vulnerability-reporting")
if [ "$(printf '%s' "$answer" | tr -d ' \n')" != '{"enabled":true}' ]; then
	echo "check-pvr: private vulnerability reporting is not on" >&2
	exit 1
fi
echo "check-pvr: on"
