#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Fails when a Go package that the binary is built from (the module itself
# excluded) has a licence outside the allow-list (design 7), or one that
# cannot be identified.
# Usage: check-licences.sh [module-dir]
set -eu

# Pinned; go run verifies the module against the checksum database.
GO_LICENSES=github.com/google/go-licenses/v2@v2.0.1
ALLOWED=MIT,BSD-2-Clause,BSD-3-Clause,ISC,Apache-2.0,MPL-2.0

cd "${1:-.}"
module=$(go list -m)
go run "$GO_LICENSES" check --allowed_licenses="$ALLOWED" --ignore "$module" ./...
echo "check-licences: ok"
