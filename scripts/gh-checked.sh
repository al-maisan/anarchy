#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Runs the private-word check (design 7) on the text of a PR, issue or
# comment, then gh with the same arguments; see cmd/anarchy-gate.
# Usage: gh-checked.sh {pr|issue} {create|edit|comment} [gh args...]
exec "${ANARCHY_GATE_DIR:-$HOME/.config/anarchy}/hook/anarchy-gate" gh "$@"
