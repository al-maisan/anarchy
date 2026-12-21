# SPDX-License-Identifier: AGPL-3.0-or-later

# The commit and the "modified" flag come from Go's embedded VCS info
# (internal/buildinfo); only the version is injected.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/al-maisan/anarchy/internal/buildinfo.version=$(VERSION)

.PHONY: build test spdx clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/anarchy ./cmd/anarchy

test:
	go vet ./...
	go test -race ./...
	scripts/check-spdx_test.sh

spdx:
	scripts/check-spdx.sh

clean:
	rm -rf bin dist
