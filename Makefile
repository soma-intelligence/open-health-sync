# SPDX-License-Identifier: AGPL-3.0-only
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT)

.PHONY: setup build image test test-race released-migrations compose-image-check test-js lint integration contract e2e backup-test reliability upgrade-test guard fhir-validate release-check record sdk sdk-test console console-dev console-e2e console-ui-e2e

setup:
	git config core.hooksPath .githooks

build:
	go build -ldflags "$(LDFLAGS)" -o bin/ohs ./cmd/ohs

# Multi-arch image, cross-compiled by Go (no emulation). Needs docker buildx.
# Not pushed: add --push and a registry tag to publish.
image:
	docker buildx build --platform linux/amd64,linux/arm64 \
		--build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
		-f deploy/Dockerfile -t ohs .

test:
	go test ./...

# The unit tests under the race detector (needs cgo: a C compiler). CI runs it
# as its own job.
test-race:
	go test -race ./...

# Rewrites internal/db/released_migrations.txt from the migrations on disk,
# keeping its comment header. The release pull request runs it with the tag
# to come, so the next cycle cannot add a migration below this release's:
#   make released-migrations RELEASE_TAG=v0.6.0
released-migrations:
	@test -n "$(RELEASE_TAG)" || { echo "released-migrations: set RELEASE_TAG=vX.Y.Z" >&2; exit 2; }
	@f=internal/db/released_migrations.txt; \
	{ grep '^#' $$f | grep -v '^# release '; echo "# release $(RELEASE_TAG)"; \
	  ls internal/db/migrations/*.up.sql | sed 's|.*/||; s|_.*||' | sort -u; } > $$f.tmp && mv $$f.tmp $$f
	go test -count=1 -run 'TestMigrationFiles|TestCheckMigrationFiles' ./internal/db/

# The image deploy/docker-compose.yml runs by default exists in the registry
# (needs curl and the network). CI runs it every day on main.
compose-image-check:
	scripts/check-compose-image.sh

# The share viewer's pure JavaScript helpers (Node 22+, no npm install). The
# console's own tests run with npm test in web/console.
test-js:
	node --test internal/shl/viewer/view.test.mjs

# golangci-lint v2 with .golangci.yml (the integration suites included). CI
# runs the same version: go install
# github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
lint:
	golangci-lint run ./...

integration:
	# The ETL package starts multiple disposable databases and can exceed
	# Go's default ten-minute package timeout on shared runners.
	go test -timeout 30m -tags integration ./...

# API contract: the quickstart calls in process, checked against api/openapi.yaml
# (testcontainers; also part of `make integration`).
contract:
	go test -tags integration -count=1 ./test/contract/

# Quickstart end to end on the compose stack (project OHS_E2E_PROJECT, default
# ohs-e2e, port OHS_E2E_PORT, default 18080). Needs docker, curl, jq. The helper tests run
# first.
e2e:
	test/e2e/lib_test.sh
	test/e2e/quickstart.sh

# Backup and restore end to end on the compose stack (project OHS_E2E_PROJECT,
# default ohs-backup, port OHS_E2E_PORT, default 18082): scripts/backup.sh,
# destroy the stack with its volumes, scripts/restore.sh, compare. Needs docker,
# curl, jq and go. See docs/backup-and-restore.md.
backup-test:
	test/e2e/backup_restore.sh

# kill -9 crash recovery on the compose stack (project OHS_E2E_PROJECT, default ohs-rel, port
# OHS_E2E_PORT, default 18081). Takes over 10 minutes: a job cut by the crash
# is reclaimed after the queue's visibility timeout. CI runs it on main and
# nightly (.github/workflows/reliability.yml).
reliability:
	test/e2e/reliability.sh

# Upgrade from the last release: builds it from its tag, fills it with the
# Apple Health fixture, then migrates to this checkout and compares the reads
# (Postgres in Docker, binaries on the host, port OHS_UPGRADE_PORT, default
# 18082). OHS_UPGRADE_FROM picks another tag: v0.3.0 is the last release that
# stored health data in clear, and CI runs both. Needs docker, git with the
# tags, go, curl, jq. See docs/self-hosting.md#upgrading.
upgrade-test:
	test/upgrade/upgrade.sh

# Record one connector against a real account, anonymized on this machine
# (docs/connectors/recording.md). Never in CI: CI replays the recordings in
# test/recorded as part of `make test`.
#   make record PROVIDER=withings
record:
	OHS_RECORD_PROVIDER=$(PROVIDER) go test -tags record -run TestRecord -count=1 -v -timeout 30m ./test/recorded/

# The server-side SDKs (sdks/server), the Postman collection (api/collections)
# and the webhook test vectors, generated from api/openapi.yaml. A unit test
# fails when the committed files are not what this writes.
sdk:
	go run ./internal/sdkgen/cmd/sdkgen

# The SDKs' own tests, as CI runs them. Needs Node.js 22 and Python 3.9+.
sdk-test:
	cd sdks/server/typescript && npm ci && npm run check && npm test
	cd sdks/server/python && python3 -m unittest discover -s tests

guard:
	scripts/guard_test.sh
	scripts/guard.sh

# The FHIR golden files through the official HL7 validator (FHIR R4). Needs
# Java 17+ and the network; CI runs it when internal/fhir changes
# (.github/workflows/fhir-validate.yml). See docs/fhir.md.
fhir-validate:
	scripts/fhir-validate.sh

# Checks to run before tagging a release, with the tag to come:
#   make release-check RELEASE_TAG=v0.6.0
# The tag's release notes, the compose default version and the list of
# released migrations (make released-migrations), build, vet, unit
# tests, the forbidden-terms guard (set OHS_TERMS_FILE or
# OHS_FORBIDDEN_TERMS), a secret scan when gitleaks is installed, and the
# generated data model doc. Docker suites (integration, e2e, reliability)
# stay separate.
release-check: build
	@test -n "$(RELEASE_TAG)" || { echo "release-check: set RELEASE_TAG=vX.Y.Z" >&2; exit 2; }
	scripts/check-release-version.sh $(RELEASE_TAG)
	go vet ./...
	go test ./...
	scripts/guard.sh
	@if command -v gitleaks >/dev/null 2>&1; then \
		gitleaks detect --redact --config .gitleaks.toml; \
	else \
		echo "release-check: gitleaks not installed, skipping secret scan" >&2; \
	fi
	go test -count=1 -run TestCommittedDocIsCurrent ./internal/model/cmd/gendocs/

# The React admin console (web/console): installs the pinned packages, writes
# src/api/schema.ts from api/openapi.yaml and builds into internal/console/dist,
# which is committed and embedded. Needs Node.js 22. CI fails when the committed
# build or schema differ from what this writes.
console:
	cd web/console && npm ci && npm run schema && npm run build

# The console's dev server on port 5173, proxying the API to OHS_DEV_TARGET
# (default http://localhost:8080).
console-dev:
	cd web/console && npm run dev

# The console's browser tests (Playwright). Needs OHS_E2E_DATABASE_URL.
console-e2e:
	cd web/console && npx playwright test

# The console against the compose stack, Playwright in its own container.
# Needs docker, curl and jq only. Screenshots in test/e2e/console-ui/out.
console-ui-e2e:
	test/e2e/console_ui.sh
