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

# Exceptions, each for exactly one module version, with the licence checked
# by hand. Any other version of the module fails again.
#   github.com/altcha-org/altcha-lib-go/v2: MIT (Daniel Regeci), in the
#   repository's LICENSE.txt, which lies outside the v2/ module directory.
EXCEPTIONS=${LICENCE_EXCEPTIONS-"github.com/altcha-org/altcha-lib-go/v2@v2.5.0"}

cd "${1:-.}"
module=$(go list -m)
ignore="--ignore $module"
for e in $EXCEPTIONS; do
	path=${e%@*} want=${e##*@}
	have=$(go list -m -f '{{.Version}}' "$path" 2>/dev/null || true)
	if [ -z "$have" ]; then
		continue # not used (any more)
	fi
	if [ "$have" != "$want" ]; then
		echo "check-licences: $path is at $have, the exception is for $want: check its licence again" >&2
		exit 1
	fi
	ignore="$ignore --ignore $path"
done
# shellcheck disable=SC2086 # word splitting of the --ignore flags is wanted
go run "$GO_LICENSES" check --allowed_licenses="$ALLOWED" $ignore ./...
echo "check-licences: ok"
