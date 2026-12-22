#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Runs the private-word check (design 7) on the text of a PR, issue,
# comment, review or API call, then gh with the same arguments; see
# cmd/anarchy-gate.
# Usage: gh-checked.sh {pr|issue} {create|edit|comment|close} [gh args...]
#        gh-checked.sh pr review [gh args...] | gh-checked.sh api [gh args...]
exec "${ANARCHY_GATE_DIR:-$HOME/.config/anarchy}/hook/anarchy-gate" gh "$@"
