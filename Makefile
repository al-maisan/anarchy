# SPDX-License-Identifier: AGPL-3.0-or-later

# The commit and the "modified" flag come from Go's embedded VCS info
# (internal/buildinfo); only the version is injected.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/al-maisan/anarchy/internal/buildinfo.version=$(VERSION)

.PHONY: ci build test test-web test-scripts fuzz lint vuln spdx licences repro secrets go-version examples radicale web hooks clean

# Everything CI runs (except the daily go-version check and the
# vulnerability-reporting check); run it before every push.
ci: lint test test-web test-scripts fuzz spdx licences vuln build repro secrets examples radicale

# The deployment examples parse, score and fail closed (systemd-analyze,
# nft, caddy where available; REQUIRE_TOOLS=1 makes a missing tool fail).
examples:
	scripts/check-examples.sh

# Integration tests against a throwaway Radicale with the shipped rights
# file (design 6). Needs python3 and network (pip), or RADICALE_PYTHON
# pointing at a Python with the pinned Radicale.
radicale:
	scripts/radicale-test.sh

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/anarchy ./cmd/anarchy
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/anarchy-provision ./cmd/anarchy-provision

# -count=1: test results are never taken from the build cache. CI runs the
# tests in three jobs: PART=a and PART=b run the tests matching their
# pattern (-run), PART=rest all the others (-skip with both patterns), so
# no test can be in none of them.
PART_a := ^TestReschedulePaused$$
PART_b := ^Test(NoMailJunkKeepsBooking|NoOracle)$$
PART ?=
test:
	@case '$(PART)' in \
		'') set -- ;; \
		a) set -- -run '$(PART_a)' ;; \
		b) set -- -run '$(PART_b)' ;; \
		rest) set -- -skip '$(PART_a)|$(PART_b)' ;; \
		*) echo "test: PART is a, b, rest or empty" >&2; exit 1 ;; \
	esac; \
	set -x; go test -race -count=1 "$$@" ./...

# The web app in headless Chrome against a real anarchy-api (design 3.2);
# skipped when no Chrome is found (CI sets CHROME).
CHROME ?= $(shell command -v google-chrome chromium 2>/dev/null | head -n 1)
test-web:
	ANARCHY_CHROME='$(CHROME)' go test -count=1 -run '^TestBrowser$$' -v ./web/

# The web app as installed under /usr/share/anarchy/web (design 3.2): the
# two pages and _/, with the build's version and commit in _/build.json.
web:
	rm -rf bin/web
	mkdir -p bin/web
	cp -R web/book.html web/link.html web/_ bin/web/
	printf '{"version":"%s","commit":"%s"}\n' '$(VERSION)' "$$(git rev-parse HEAD)" >bin/web/_/build.json

# Tests of the scripts; check-licences_test.sh needs network on the first run.
test-scripts:
	scripts/check-spdx_test.sh
	scripts/check-licences_test.sh
	scripts/go-version-check_test.sh
	scripts/pre-push_test.sh
	scripts/anarchyctl_test.sh
	scripts/gh-checked_test.sh

# Short fuzz runs of every Fuzz target (FUZZTIME each), found in the test
# files, so a new target cannot be left out. CI runs them in SHARDS
# parallel jobs; shard SHARD (0-based) takes every SHARDS-th target.
FUZZTIME ?= 10s
SHARD ?= 0
SHARDS ?= 1
fuzz:
	@[ "$(SHARD)" -ge 0 ] 2>/dev/null && [ "$(SHARD)" -lt "$(SHARDS)" ] 2>/dev/null || \
		{ echo "fuzz: want 0 <= SHARD < SHARDS" >&2; exit 1; }; \
	targets=$$(grep -rHoE --include='*_test.go' '^func Fuzz[A-Za-z0-9_]*\(' cmd internal | sed 's/($$//' | sort); \
	[ -n "$$targets" ] || { echo "fuzz: no targets found" >&2; exit 1; }; \
	echo "$$targets" | awk -v s=$(SHARD) -v n=$(SHARDS) 'NR % n == s' | while IFS=: read -r file fn; do \
		fn=$${fn#func }; echo "fuzz: $$fn"; \
		go test -run='^$$' -fuzz="^$$fn$$" -fuzztime=$(FUZZTIME) "./$$(dirname "$$file")/" || exit 1; \
	done

lint:
	test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	go mod tidy -diff
	go vet ./...
	go tool staticcheck ./...
	shellcheck -x $$(git ls-files '*.sh') examples/scripts/anarchy-check-rules examples/scripts/anarchyctl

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
