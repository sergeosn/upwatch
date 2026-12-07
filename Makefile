.DEFAULT_GOAL := help

BIN           := bin/upwatch
GOLANGCI_LINT ?= golangci-lint
COVER_DIR     := coverage

# Build information embedded with -ldflags -X (FR-35 `upwatch version`).
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

IMAGE ?= upwatch:dev

# govulncheck is run with `go run` at a pinned version, not a go.mod tool line (PLAN S-7).
GOVULNCHECK_VERSION ?= v1.10.0

.PHONY: help build run test test-integration test-e2e test-all loadtest cover cover-check lint fmt vuln migrate-up migrate-down docker-build up down logs

help: ## List available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build the binary into bin/upwatch
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/upwatch

run: build ## Build and run the local binary (pass arguments with ARGS=...)
	./$(BIN) $(ARGS)

test: ## Run unit tests with the race detector
	go test -race -count=1 -shuffle=on ./...

test-integration: ## Run unit + integration tests (needs Docker); writes coverage/integration.out
	@mkdir -p $(COVER_DIR)
	go test -race -count=1 -shuffle=on -tags integration -covermode=atomic -coverpkg=./internal/... -coverprofile=$(COVER_DIR)/integration.out ./...

test-e2e: ## Run end-to-end tests: the whole app in-process against Postgres (needs Docker)
	go test -race -count=1 -shuffle=on -tags e2e ./test/e2e/...

test-all: test test-integration test-e2e ## Run unit, integration and e2e tests

# The load test measures a release build of the app as a subprocess, so it runs
# without -race. LOAD_DURATION (default 10m) shortens the NFR-1 window for dry runs.
loadtest: ## Run the NFR-1–NFR-3 load test and print its report (needs Docker; LOAD_DURATION=2m for a dry run)
	go test -tags load -count=1 -v -timeout 60m ./test/load/...

migrate-up: build ## Apply pending migrations (needs UPWATCH_DATABASE_URL or a config file)
	./$(BIN) migrate up

migrate-down: build ## Roll back the latest migration (needs UPWATCH_DATABASE_URL or a config file)
	./$(BIN) migrate down

docker-build: ## Build the container image (IMAGE, default upwatch:dev) with version build args
	docker build \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg DATE=$(DATE) \
		-t $(IMAGE) .

up: ## Start the compose stack (postgres + upwatch + prometheus), rebuilding the image; waits until healthy
	docker compose up -d --build --wait

down: ## Stop the compose stack (keeps the database volume)
	docker compose down

logs: ## Follow the compose stack logs
	docker compose logs -f

cover: ## Run unit tests with coverage of ./internal/... (profile + HTML in coverage/)
	@mkdir -p $(COVER_DIR)
	go test -race -count=1 -shuffle=on -covermode=atomic -coverpkg=./internal/... -coverprofile=$(COVER_DIR)/unit.out ./...
	go tool cover -html=$(COVER_DIR)/unit.out -o $(COVER_DIR)/unit.html

cover-check: ## Check NFR-14 coverage gates on every profile in coverage/
	@profiles="$$(ls $(COVER_DIR)/*.out 2>/dev/null)"; \
	if [ -z "$$profiles" ]; then echo "no profiles in $(COVER_DIR)/; run 'make cover' first" >&2; exit 2; fi; \
	bash scripts/coverage-check.sh $$profiles

lint: ## Run golangci-lint (v2, config .golangci.yml)
	$(GOLANGCI_LINT) run ./...

fmt: ## Format code with gofumpt and goimports
	$(GOLANGCI_LINT) fmt ./...

vuln: ## Scan for known vulnerabilities with govulncheck (same command as CI)
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...
