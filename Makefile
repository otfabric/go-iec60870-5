# HELP
# This will output the help for each task
# thanks to https://marmelab.com/blog/2016/02/29/auto-documented-makefile.html

.DEFAULT_GOAL := help

.PHONY: help all build examples fmt fmt-check lint lint-ci vet vuln test e2e coverage coverage-check coverage-pkg-check coverpkg-check cover bench fuzz chaos cross check clean interop interop-iec101 interop-iec102 interop-iec103 test-interop docs-check captures-verify captures-fetch captures-extended captures-oracle captures-manifest test-cbsigma
help: ## This help
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z0-9_-]+:.*?## / {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# Parent otfabric/go.work does not list this module; isolate toolchain commands.
export GOWORK := off

# CI formats and lints with the Go version from go.mod, not with the toolchain installed here.
# gofmt's output changes between Go releases (comment alignment, for one), so formatting is
# done with that version, and `fmt-check` also requires the local gofmt to agree: a file that
# two versions format differently fails CI on one side or the other.
GO_MOD_VERSION := $(shell sed -nE 's/^go ([0-9]+\.[0-9]+).*/\1/p' go.mod | head -n1)
GOFMT_CI = $(shell GOTOOLCHAIN=go$(GO_MOD_VERSION).0 go env GOROOT)/bin/gofmt

# docsync release of docs-check (DOC-008).
DOCSYNC_VERSION := v0.4.0

# Output directory for generated binaries
BIN_DIR := bin
# Library packages: tests and coverage (exclude examples and test helpers)
TEST_PKGS := $(shell go list ./... | grep -v '/examples' | grep -v '/internal/testutil' | grep -v '/internal/station')

# Coverage counts these production packages, measured together, so that the
# e2e suite counts for the packages it exercises. Exclusions: TESTING.md.
COVER_PKGS := $(shell go list ./... | grep -v -e '/examples' -e '/internal/testutil' -e '/internal/station' -e '/internal/capture' -e '/e2e' -e '/interop' | paste -sd, -)

# Build tag of the interop package (excluded from default ./... builds).
INTEROP_TAGS := interop

# Reference implementations for 'make interop': the IEC 104 images of
# otfabric/iec60870-5-interop v0.5.0 (contract 2.3; lib60870-C v2.4.1,
# OpenMUC j60870 1.8.0, wendy512/iec104 v1.0.4 on go-iecp5 v1.2.6,
# cB-Sigma/iec60870 v0.3.0 with IEC 62351-5, pascaldekloe/part5 v0.3.0),
# pinned by multi-arch index digest (manifest.json of the release).
# Keep in step with iec104/interop/harness.go. Override to test other builds, e.g.
#   make interop IEC104_INTEROP_OPENMUC_IMAGE=ghcr.io/otfabric/iec60870-5-interop-iec104-openmuc:dev
IEC104_INTEROP_LIB60870_IMAGE ?= ghcr.io/otfabric/iec60870-5-interop-iec104-lib60870@sha256:6b5579313245cda64a31f308b0b83b01041698807539e2ed6b5885ee9d929a34
IEC104_INTEROP_OPENMUC_IMAGE  ?= ghcr.io/otfabric/iec60870-5-interop-iec104-openmuc@sha256:eebe06e6bdd2a7c23ac66d49c79249f56cae3d88d64ac1e6890d8bc905e83308
IEC104_INTEROP_WENDY512_IMAGE ?= ghcr.io/otfabric/iec60870-5-interop-iec104-wendy512@sha256:522ccfd92c095e3a90cc67d6f71b4b82b96e8411d28678a59e312259d43b1c55
IEC104_INTEROP_CBSIGMA_IMAGE  ?= ghcr.io/otfabric/iec60870-5-interop-iec104-cbsigma@sha256:68f025d84b0f16c412aa0e23c036152ae73b1b23d9012aa009d4ca13c65ed53e
IEC104_INTEROP_PART5_IMAGE    ?= ghcr.io/otfabric/iec60870-5-interop-iec104-part5@sha256:4a623326447c479f439d7ca1276039d4671ca731809b2957f44855b1f6ac884a

all: build ## Default target: build the examples

build: ## Build the example client and server into ./bin
	@echo "Building examples"
	@mkdir -p $(BIN_DIR)
	@for dir in iec104/examples/*/ iec101/examples/*/ iec103/examples/*/ iec102/examples/*/; do \
		std="$$(echo "$$dir" | cut -d/ -f1)"; name="$$(basename "$$dir")"; \
		go build -o "$(BIN_DIR)/example-$$std-$$name" "./$$dir"; \
	done

# The self-contained examples: each starts both sides and exits by itself.
RUN_EXAMPLES := iec104/examples/quickstart iec104/examples/commands iec104/examples/files iec104/examples/events iec104/examples/redundancy iec104/examples/tls iec104/examples/secure iec104/examples/observability iec101/examples/quickstart iec103/examples/quickstart iec102/examples/quickstart

examples: ## Run the self-contained examples (each must exit successfully)
	@for e in $(RUN_EXAMPLES); do \
		echo "Running example $$e"; \
		go run ./$$e >/dev/null || { echo "example $$e failed"; exit 1; }; \
	done

fmt: ## Format Go code with the gofmt of the Go version in go.mod (what CI uses)
	@echo "Running gofmt (go$(GO_MOD_VERSION))"
	@$(GOFMT_CI) -w .

fmt-check: ## Fail if the go.mod-version gofmt or the local gofmt would change any file
	@echo "Checking formatting (gofmt go$(GO_MOD_VERSION) and local $$(go env GOVERSION))"
	@ci="$$($(GOFMT_CI) -l .)"; loc="$$(gofmt -l .)"; \
	if [ -n "$$ci$$loc" ]; then \
		[ -z "$$ci" ] || { echo "Not formatted for gofmt go$(GO_MOD_VERSION) (CI):"; echo "$$ci"; }; \
		[ -z "$$loc" ] || { echo "Not formatted for the local gofmt:"; echo "$$loc"; }; \
		echo "Files must be stable under both. Run 'make fmt'; if the two versions still disagree,"; \
		echo "restructure the code they format differently (e.g. move trailing comments onto their own lines)."; \
		exit 1; \
	fi

lint: ## Run staticcheck (includes -tags=interop for the interop suites)
	@echo "Running staticcheck"
	@staticcheck -tags=$(INTEROP_TAGS) ./...

lint-ci: ## Run golangci-lint (build-tags include interop; see .golangci.yml)
	@echo "Running golangci-lint"
	@golangci-lint run ./...

vet: ## Run go vet (includes -tags=interop compile of ./interop)
	@echo "Running go vet"
	@go vet -tags=$(INTEROP_TAGS) ./...

vuln: ## Run govulncheck
	@echo "Running govulncheck"
	@govulncheck ./...

test: ## Run the library tests with the race detector
	@echo "Running tests"
	@go test -count=1 -race $(TEST_PKGS)

e2e: ## Run the end-to-end suites of every companion standard (client against server, in memory and on loopback)
	@echo "Running end-to-end tests"
	@go test -count=1 -race ./iec101/e2e/... ./iec102/e2e/... ./iec103/e2e/... ./iec104/e2e/...

coverage: ## Run tests with coverage on the library packages (writes coverage.out)
	@echo "Running coverage"
	@go test -count=1 -race -coverprofile=coverage.out -covermode=atomic -coverpkg=$(COVER_PKGS) $(TEST_PKGS)

# Same floor as coverage-min in .github/workflows/ci.yml.
COVER_MIN := 90
# Per-package floor (TEST-012): the lowest package measures 94.6 %. Needs the
# -coverpkg coverage.out of `make coverage`.
COVER_PKG_MIN := 90
coverage-check: coverage ## Fail if total coverage of the library packages is below COVER_MIN
	@total=$$(go tool cover -func=coverage.out | awk '/^total:/ {sub("%","",$$3); print $$3}'); \
	awk -v t="$$total" -v m="$(COVER_MIN)" 'BEGIN { if (t+0 < m+0) { printf "coverage %.1f%% < %s%%\n", t, m; exit 1 } else printf "coverage %.1f%% >= %s%%\n", t, m }'

coverage-pkg-check: coverage ## Fail when a package is below COVER_PKG_MIN
	@awk -v m="$(COVER_PKG_MIN)" 'NR > 1 { n[$$1] = $$2; if ($$3 > 0) h[$$1] = 1 } \
	END { for (k in n) { p = k; sub(/\/[^\/]*$$/, "", p); s[p] += n[k]; if (k in h) c[p] += n[k] } \
	for (p in s) { v = 100 * c[p] / s[p]; if (v < m) { printf "%s: %.1f%% < %s%%\n", p, v, m; bad = 1 } } exit bad }' coverage.out

coverpkg-check: ## Fail if CI's coverpkg differs from COVER_PKGS
	@ci=$$(sed -nE 's/^ *coverpkg: *"?([^"]*)"?/\1/p' .github/workflows/ci.yml | head -1); \
	[ "$$ci" = "$(COVER_PKGS)" ] || { echo "ci.yml coverpkg differs from COVER_PKGS"; exit 1; }

cover: coverage ## Open coverage report in browser
	@echo "Opening coverage report"
	@go tool cover -html=coverage.out

bench: ## Run the codec benchmarks
	@echo "Running benchmarks"
	@go test -count=1 -run='^$$' -bench=. -benchmem ./iec104/apci ./asdu ./ft12 ./cp

# Duration each fuzz target runs. Override with FUZZTIME=... (e.g. FUZZTIME=5m).
FUZZTIME ?= 30s
fuzz: ## Run every Fuzz target for FUZZTIME (targets discovered, never listed)
	@echo "Fuzzing (FUZZTIME=$(FUZZTIME))"
	@for pkg in $(TEST_PKGS); do \
		for t in $$(go test -list '^Fuzz' $$pkg | grep '^Fuzz'); do \
			echo "fuzz $$pkg $$t"; \
			go test -run '^$$' -fuzz "^$$t$$" -fuzztime $(FUZZTIME) $$pkg || exit 1; \
		done; \
	done

# Seconds of each chaos seed and number of seeds. The defaults are the nightly run's.
CHAOS_SECONDS ?= 30
CHAOS_SEEDS ?= 20
# The chaos suites: IEC 104 over TCP, the serial standards over a faulty
# in-memory line (IEC 101 runs every seed unbalanced and balanced). Narrow
# it with e.g. CHAOS_PKGS=./iec103/e2e/.
CHAOS_PKGS ?= ./iec104/e2e/ ./iec101/e2e/ ./iec102/e2e/ ./iec103/e2e/
chaos: ## Run the chaos tests of CHAOS_PKGS for CHAOS_SEEDS seeds of CHAOS_SECONDS each
	@E2E_CHAOS_SECONDS=$(CHAOS_SECONDS) E2E_CHAOS_SEEDS=$(CHAOS_SEEDS) go test -count=1 -race -timeout=90m -run '^TestChaos$$' $(CHAOS_PKGS)

cross: ## Cross-compile without cgo (build only, the tests do not run there)
	@for p in linux/amd64 linux/arm64 linux/arm darwin/arm64 windows/amd64; do \
		echo "Building $$p"; \
		CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} go build ./... || exit 1; \
	done

test-interop: ## IEC 104 against the lib60870, OpenMUC, wendy512, cB-Sigma and part5 images of iec60870-5-interop (needs Docker; V=1 for -v)
	@echo "Running interop tests against $(IEC104_INTEROP_LIB60870_IMAGE), $(IEC104_INTEROP_OPENMUC_IMAGE), $(IEC104_INTEROP_WENDY512_IMAGE), $(IEC104_INTEROP_CBSIGMA_IMAGE) and $(IEC104_INTEROP_PART5_IMAGE)"
	@IEC104_INTEROP_LIB60870_IMAGE="$(IEC104_INTEROP_LIB60870_IMAGE)" \
		IEC104_INTEROP_OPENMUC_IMAGE="$(IEC104_INTEROP_OPENMUC_IMAGE)" \
		IEC104_INTEROP_WENDY512_IMAGE="$(IEC104_INTEROP_WENDY512_IMAGE)" \
		IEC104_INTEROP_CBSIGMA_IMAGE="$(IEC104_INTEROP_CBSIGMA_IMAGE)" \
		IEC104_INTEROP_PART5_IMAGE="$(IEC104_INTEROP_PART5_IMAGE)" \
		go test -tags=$(INTEROP_TAGS) -count=1 -timeout=30m $(if $(V),-v,) ./iec104/interop/...

interop: test-interop ## Alias for test-interop

interop-iec101: ## IEC 101 against the lib60870-C, cB-Sigma and digitalpetri images of iec60870-5-interop (needs Docker; images: iec101/interop/harness.go)
	@echo "Running IEC 101 interop tests"
	@IEC101_REQUIRE_INTEROP=$${IEC101_REQUIRE_INTEROP:-1} go test -tags=$(INTEROP_TAGS) -count=1 -timeout=40m ./iec101/interop/...

interop-iec102: ## IEC 102: the gisce/iec870ree client of iec60870-5-interop against iec102/server (needs Docker; image: iec102/interop/harness.go; V=1 for -v)
	@echo "Running IEC 102 interop tests"
	@IEC102_REQUIRE_INTEROP=$${IEC102_REQUIRE_INTEROP:-1} go test -tags=$(INTEROP_TAGS) -count=1 -timeout=20m $(if $(V),-v,) ./iec102/interop/...

interop-iec103: ## IEC 103 against the vitusdong, ARIEC103, Open103 and go-iecp5 images of iec60870-5-interop (needs Docker; images: iec103/interop/harness.go; V=1 for -v)
	@echo "Running IEC 103 interop tests"
	@IEC103_REQUIRE_INTEROP=$${IEC103_REQUIRE_INTEROP:-1} go test -tags=$(INTEROP_TAGS) -count=1 -timeout=40m $(if $(V),-v,) ./iec103/interop/...

test-cbsigma: ## Run the IEC 62351-5 differential tests against cB-Sigma/iec60870 (a module of its own, needs Go 1.26)
	@echo "Running the application-layer security tests against cB-Sigma/iec60870"
	@cd iec104/interop/cbsigma && go test -count=1 -race ./...

# Recorded traffic (<standard>/testdata/captures/README.md). The committed
# captures run in `make test`; these targets check them, fetch the full
# recordings that are not committed, and regenerate what is derived from them.
CAPTURE_DIRS := iec104/testdata/captures iec101/testdata/captures iec103/testdata/captures iec102/testdata/captures
CAPTURE_PKGS := ./iec101/internal/capture/ ./iec103/internal/capture/ ./iec102/internal/capture/
captures-verify: ## Check the committed captures against the SHA256SUMS of every testdata/captures directory
	@for d in $(CAPTURE_DIRS); do \
		(cd $$d && if command -v sha256sum >/dev/null; then sha256sum -c --quiet SHA256SUMS; else shasum -a 256 -c --quiet SHA256SUMS; fi) || exit 1; \
		echo "$$d: SHA256SUMS ok"; \
	done

captures-fetch: ## Download the captures listed in iec104/testdata/captures/CACHED into the git-ignored cache and verify their SHA256
	@./scripts/fetch-captures.sh

captures-extended: captures-fetch ## Run the IEC 104 replay suites over the committed and the cached captures (IEC104_CAPTURE_CACHE moves the cache)
	@IEC104_CAPTURE_EXTENDED=1 $(if $(IEC104_CAPTURE_CACHE),IEC104_CAPTURE_CACHE=$(abspath $(IEC104_CAPTURE_CACHE)),) go test -count=1 -timeout 30m -run '^TestCapture' ./iec104/client/ ./iec104/server/

captures-oracle: ## Regenerate the tshark oracle files next to the committed captures (needs tshark)
	@IEC104_CAPTURE_ORACLE=1 go test -count=1 -run '^TestGenerateOracle$$' ./iec104/internal/capture/
	@CAPTURE_ORACLE=1 go test -count=1 -run '^TestGenerateOracle$$' $(CAPTURE_PKGS)

captures-manifest: ## Regenerate the manifests, SHA256SUMS of the serial standards, and the fuzz seeds taken from the captures
	@IEC104_CAPTURE_GENERATE=1 go test -count=1 -run '^(TestManifest|TestGenerateFuzzSeeds)$$' ./iec104/internal/capture/
	@CAPTURE_GENERATE=1 go test -count=1 -run '^(TestManifest|TestGenerateFuzzSeeds)$$' $(CAPTURE_PKGS)

# The documents against the code (DOC-008): docsync, as docs-check.yml runs it.
docs-check: ## Check that the documents agree with the code (docsync)
	@go run github.com/otfabric/docsync@$(DOCSYNC_VERSION) check .

check: fmt fmt-check lint lint-ci vet vuln captures-verify test coverpkg-check coverage-pkg-check examples docs-check ## Run format + lint + vet + vuln + test + per-package coverage

clean: ## Remove generated binaries and coverage artifacts
	@echo "Cleaning up"
	@rm -rf $(BIN_DIR) coverage.out coverage.html
