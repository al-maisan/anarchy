# SPDX-License-Identifier: AGPL-3.0-or-later

# The commit and the "modified" flag come from Go's embedded VCS info
# (internal/buildinfo); only the version is injected.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/al-maisan/anarchy/internal/buildinfo.version=$(VERSION)

.PHONY: ci build test test-scripts fuzz lint vuln spdx licences repro secrets go-version hooks clean

# Everything CI runs (except the daily go-version check and the
# vulnerability-reporting check); run it before every push.
ci: lint test test-scripts fuzz spdx licences vuln build repro secrets

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/anarchy ./cmd/anarchy

test:
	go test -race ./...

# Tests of the scripts; check-licences_test.sh needs network on the first run.
test-scripts:
	scripts/check-spdx_test.sh
	scripts/check-licences_test.sh
	scripts/go-version-check_test.sh
	scripts/pre-push_test.sh
	scripts/gh-checked_test.sh

# Short fuzz runs of the parsers (FUZZTIME per target).
FUZZTIME ?= 10s
fuzz:
	for t in gate:FuzzParseCommit gate:FuzzParseTag gate:FuzzParseArmor gate:FuzzCheckSignaturePacket \
		gate:FuzzScan config:FuzzParseMain keys:FuzzVerify keys:FuzzNoMailVerify \
		request:FuzzDecodeBook request:FuzzDecodeLink syncapi:FuzzParseEntry syncapi:FuzzDecodeInbox \
		caldav:FuzzParseCalendar caldav:FuzzParseMultistatus; do \
		go test -run='^$$' -fuzz="^$${t#*:}$$" -fuzztime=$(FUZZTIME) ./internal/$${t%%:*}/ || exit 1; \
	done

lint:
	test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	go mod tidy -diff
	go vet ./...
	go tool staticcheck ./...
	shellcheck -x $$(git ls-files '*.sh')

vuln:
	go tool govulncheck ./...

spdx:
	scripts/check-spdx.sh

licences:
	scripts/check-licences.sh

# Two builds of HEAD must be byte-identical.
repro:
	scripts/repro-build.sh '$(VERSION)'

secrets:
	scripts/secret-scan.sh

# Fails when a newer Go patch release of the pinned toolchain is out.
go-version:
	scripts/go-version-check.sh

# Builds the private-word gate (cmd/anarchy-gate) and installs the pre-push
# hook for this clone (maintainers).
hooks:
	scripts/setup-hooks.sh

clean:
	rm -rf bin dist
