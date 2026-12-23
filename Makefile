SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := build

GO ?= go
NPM ?= npm
VERSION ?= dev
BUILD_DIR ?= $(CURDIR)/.tmp/build
RELEASE_DIR ?= $(CURDIR)/.tmp/release/$(VERSION)
TOOLS_DIR ?= $(CURDIR)/.tmp/tools
GOLANGCI_LINT := $(TOOLS_DIR)/golangci-lint
GO_LICENSES := $(TOOLS_DIR)/go-licenses
ACTIONLINT := $(TOOLS_DIR)/actionlint
GOLANGCI_LINT_VERSION ?= v2.16.0
GO_LICENSES_VERSION ?= v2.0.1
ACTIONLINT_VERSION ?= v1.7.12
SPECTRAL_CLI_VERSION ?= 6.17.1
SPECTRAL_RULESETS_VERSION ?= 1.23.1
WEB_INSTALL_STAMP := web/node_modules/.package-lock.json
EVIDENCE_DIR ?= $(BUILD_DIR)/evidence
EVIDENCE_ABS := $(abspath $(EVIDENCE_DIR))
NPM_CACHE_ABS := $(abspath $(TOOLS_DIR)/npm-cache)

.PHONY: all build build-server build-cli tools fmt test test-go test-web test-contract test-architecture web-install web-build-embedded lint license release release-binaries
.PHONY: conformance e2e benchmark security restore-drill phase-gate traceability-check

all: build

build: build-server build-cli

build-server: web-build-embedded
	mkdir -p "$(BUILD_DIR)/bin"
	CGO_ENABLED=0 $(GO) build -buildvcs=false -trimpath -ldflags "-X main.version=$(VERSION)" -o "$(BUILD_DIR)/bin/i18n-server" ./cmd/server

build-cli:
	mkdir -p "$(BUILD_DIR)/bin"
	CGO_ENABLED=0 $(GO) build -buildvcs=false -trimpath -ldflags "-X main.version=$(VERSION)" -o "$(BUILD_DIR)/bin/i18nctl" ./cmd/i18nctl

tools:
	mkdir -p "$(TOOLS_DIR)"
	GOBIN="$(TOOLS_DIR)" $(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	GOBIN="$(TOOLS_DIR)" $(GO) install github.com/google/go-licenses/v2@$(GO_LICENSES_VERSION)
	GOBIN="$(TOOLS_DIR)" $(GO) install github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)

fmt: web-install
	packages="$$(bash scripts/build/go-packages.sh --relative)"; \
		test -n "$$packages"; \
		$(GO) fmt $$packages
	$(NPM) --prefix web run format

test: test-web test-go test-contract test-architecture

test-go:
	bash -n scripts/build/go-packages.sh scripts/build/run-suite.sh scripts/build/release.sh
	@install -d -m 0700 "$(EVIDENCE_ABS)/go"
	@unformatted="$$(bash scripts/build/go-packages.sh --go-files | xargs gofmt -l)"; \
		if [[ -n "$$unformatted" ]]; then \
			echo "error: first-party Go files require gofmt:" >&2; \
			echo "$$unformatted" >&2; \
			exit 1; \
		fi
	packages="$$(bash scripts/build/go-packages.sh)"; \
		test -n "$$packages"; \
		umask 077; \
		$(GO) test -race $$packages 2>&1 | tee "$(EVIDENCE_ABS)/go/test.log"
	$(GO) run ./scripts/build -check

test-web: web-install
	@install -d -m 0700 "$(EVIDENCE_ABS)/web"
	$(NPM) --prefix web run format:check
	$(NPM) --prefix web run lint
	@umask 077; $(NPM) --prefix web test 2>&1 | tee "$(EVIDENCE_ABS)/web/vitest.log"
	@umask 077; $(NPM) --prefix web run build:embedded 2>&1 | tee "$(EVIDENCE_ABS)/web/build.log"

web-build-embedded: web-install
	@install -d -m 0700 "$(EVIDENCE_ABS)/web"
	@umask 077; $(NPM) --prefix web run build:embedded 2>&1 | tee "$(EVIDENCE_ABS)/web/build.log"

test-contract:
	@install -d -m 0700 "$(EVIDENCE_ABS)/contract"
	@umask 077; bash docs/contract/tests/run.sh 2>&1 | tee "$(EVIDENCE_ABS)/contract/tests.tap"
	@set +e; \
		cd api/openapi/v1 && $(NPM) exec --cache "$(NPM_CACHE_ABS)" --yes \
			--package=@stoplight/spectral-cli@$(SPECTRAL_CLI_VERSION) \
			--package=@stoplight/spectral-rulesets@$(SPECTRAL_RULESETS_VERSION) \
			-- spectral lint --fail-severity=warn --format json --ruleset spectral.yaml openapi.json \
			> "$(EVIDENCE_ABS)/contract/spectral.json" \
			2> "$(EVIDENCE_ABS)/contract/spectral.stderr.log"; \
		status=$$?; \
		set -e; \
		cat "$(EVIDENCE_ABS)/contract/spectral.stderr.log" >&2; \
		cat "$(EVIDENCE_ABS)/contract/spectral.json"; \
		echo; \
		exit $$status

test-architecture:
	@if find tests/architecture -type f -name '*.go' -print -quit 2>/dev/null | grep -q .; then \
		install -d -m 0700 "$(EVIDENCE_ABS)/architecture"; \
		umask 077; \
		$(GO) test -race -count=1 ./tests/architecture 2>&1 | tee "$(EVIDENCE_ABS)/architecture/test.log"; \
	else \
		echo "architecture tests are not present; no architecture pass is claimed"; \
	fi

web-install: $(WEB_INSTALL_STAMP)

$(WEB_INSTALL_STAMP): web/package.json web/package-lock.json
	$(NPM) --prefix web ci --no-audit --no-fund

lint: web-install
	@test -x "$(GOLANGCI_LINT)" || { echo "error: golangci-lint is missing; run 'make tools' first" >&2; exit 2; }
	@test -x "$(ACTIONLINT)" || { echo "error: actionlint is missing; run 'make tools' first" >&2; exit 2; }
	"$(ACTIONLINT)" -no-color .github/workflows/*.yml
	packages="$$(bash scripts/build/go-packages.sh --relative)"; \
		$(GO) vet $$packages; \
		"$(GOLANGCI_LINT)" run --config .github/golangci.yml $$packages
	$(NPM) --prefix web run format:check
	$(NPM) --prefix web run lint

license: web-install
	@test -s LICENSE
	@grep -q "Apache License" LICENSE
	@grep -q "Version 2.0" LICENSE
	@test -x "$(GO_LICENSES)" || { echo "error: go-licenses is missing; run 'make tools' first" >&2; exit 2; }
	mkdir -p "$(BUILD_DIR)"
	packages="$$(bash scripts/build/go-packages.sh)"; \
		"$(GO_LICENSES)" check --include_tests --disallowed_types=forbidden,restricted,reciprocal,unknown $$packages; \
		"$(GO_LICENSES)" csv --include_tests $$packages > "$(BUILD_DIR)/go-licenses.csv"
	$(NPM) --prefix web run licenses

release: web-build-embedded
	VERSION="$(VERSION)" OUTPUT_DIR="$(RELEASE_DIR)" bash scripts/build/release.sh

release-binaries: web-build-embedded
	VERSION="$(VERSION)" OUTPUT_DIR="$(RELEASE_DIR)" SKIP_CONTAINERS=1 bash scripts/build/release.sh

conformance:
	@bash scripts/build/run-suite.sh conformance "$(SUITE)"

e2e:
	@bash scripts/build/run-suite.sh e2e "$(SUITE)"

benchmark:
	@bash scripts/build/run-suite.sh benchmark "$(SUITE)"

security:
	@bash scripts/build/run-suite.sh security "$(SUITE)"

restore-drill:
	@bash scripts/build/run-suite.sh restore-drill "$(BACKEND)"

phase-gate:
	@bash scripts/build/run-suite.sh phase-gate "$(PHASE)"

traceability-check:
	@bash scripts/build/run-suite.sh traceability-check
