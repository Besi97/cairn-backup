GO ?= go
VERSION ?= dev
GOVULNCHECK_VERSION := v1.9.0

.PHONY: build fmt fmt-check vet test integration-test docker-integration-test docker-volume-test security check cross-build release release-check

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/cairn ./cmd/cairn

fmt:
	gofmt -w cmd internal schema

fmt-check:
	@test -z "$$(gofmt -l cmd internal schema)" || { gofmt -l cmd internal schema; exit 1; }

vet:
	$(GO) vet ./...

test:
	CAIRN_TEST_BORG= $(GO) test -race ./...

integration-test:
	@test -n "$(CAIRN_TEST_BORG)" || { echo "CAIRN_TEST_BORG must point to an executable Borg binary" >&2; exit 1; }
	@test -x "$(CAIRN_TEST_BORG)" || { echo "CAIRN_TEST_BORG is not executable: $(CAIRN_TEST_BORG)" >&2; exit 1; }
	CAIRN_TEST_BORG="$(CAIRN_TEST_BORG)" $(GO) test -race -count=1 -v -run '^(TestRealBorg|TestTUIRealBorg)' ./...

docker-integration-test:
	@test -n "$(CAIRN_TEST_BORG)" || { echo "CAIRN_TEST_BORG must point to an executable Borg binary" >&2; exit 1; }
	@test -x "$(CAIRN_TEST_BORG)" || { echo "CAIRN_TEST_BORG is not executable: $(CAIRN_TEST_BORG)" >&2; exit 1; }
	docker pull alpine:3.22
	@set -e; output=$$(mktemp); trap 'rm -f "$$output"' EXIT; \
	export CAIRN_TEST_BORG="$(CAIRN_TEST_BORG)" CAIRN_TEST_DOCKER=1; \
	run_test() { \
	  name=$$1; package=$$2; \
	  if ! $(GO) test -race -count=1 -v -run "^$${name}$$" "$$package" > "$$output" 2>&1; then cat "$$output"; exit 1; fi; \
	  cat "$$output"; \
	  grep -q "^--- PASS: $${name} " "$$output" || { echo "$$name did not pass (missing or skipped)" >&2; exit 1; }; \
	}; \
	run_test TestRealBorgDockerPreparation ./internal/cli; \
	run_test TestDockerExecRealContainer ./internal/workflow

security:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# Requires a local Unix socket and shared daemon-host paths (also for TMPDIR).
docker-volume-test:
	@test -n "$(CAIRN_DOCKER_TEST_IMAGE)" || { echo "CAIRN_DOCKER_TEST_IMAGE must name a helper image built from this checkout" >&2; exit 1; }
	@test "$(CAIRN_DOCKER_TRUST_SHARED_PATHS)" = 1 || { echo "Verify shared daemon paths and set CAIRN_DOCKER_TRUST_SHARED_PATHS=1" >&2; exit 1; }
	@set -e; output=$$(mktemp); trap 'rm -f "$$output"' EXIT; \
	export CAIRN_DOCKER_TEST_IMAGE="$(CAIRN_DOCKER_TEST_IMAGE)" CAIRN_DOCKER_TEST_REQUIRED=1; \
	for name in TestParallelDockerBackups TestDockerVolumeBackupRestore TestDockerBindBackupRestore TestDockerVolumeCreationRace TestDockerVolumeConsumers; do \
	  if ! $(GO) test -race -count=1 -v -run "^$${name}$$" ./internal/cli > "$$output" 2>&1; then cat "$$output"; exit 1; fi; \
	  cat "$$output"; \
	  grep -q "^--- PASS: $${name} " "$$output" || { echo "$$name did not pass (missing or skipped)" >&2; exit 1; }; \
	done

check: fmt-check vet test security

cross-build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/cairn-linux-amd64 ./cmd/cairn
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/cairn-linux-arm64 ./cmd/cairn

release:
	@test -n "$(VERSION)" || { echo "VERSION must be set (for example 0.1.0)" >&2; exit 1; }
	./scripts/package-release.sh "$(VERSION)" "$(or $(OUT_DIR),dist)"

release-check:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	  ./scripts/package-release.sh 0.0.0-test "$$tmp"; \
	  ./scripts/test-release.sh "$$tmp" 0.0.0-test
