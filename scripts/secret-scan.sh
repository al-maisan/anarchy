#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Scans the whole git history for secrets with a pinned, hash-checked
# gitleaks release. Findings are redacted: only file, line and rule are shown.
# Linux x86-64 only (CI).
set -eu

VERSION=8.30.1
SHA256=551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb
TARBALL=gitleaks_${VERSION}_linux_x64.tar.gz

cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
curl -fsSL --max-time 60 -o "$tmp/$TARBALL" \
	"https://github.com/gitleaks/gitleaks/releases/download/v${VERSION}/${TARBALL}"
printf '%s  %s\n' "$SHA256" "$tmp/$TARBALL" | sha256sum -c --quiet -
tar -xzf "$tmp/$TARBALL" -C "$tmp" gitleaks
"$tmp/gitleaks" git --redact --no-banner .
