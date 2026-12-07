.DEFAULT_GOAL := help

BIN           := bin/upwatch
GOLANGCI_LINT ?= golangci-lint
COVER_DIR     := coverage

.PHONY: help build run test test-integration cover cover-check lint fmt

help: ## List available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build the binary into bin/upwatch
	go build -trimpath -o $(BIN) ./cmd/upwatch

run: build ## Build and run the local binary (pass arguments with ARGS=...)
	./$(BIN) $(ARGS)

test: ## Run unit tests with the race detector
	go test -race -count=1 -shuffle=on ./...

test-integration: ## Run unit + integration tests (needs Docker); writes coverage/integration.out
	@mkdir -p $(COVER_DIR)
	go test -race -count=1 -shuffle=on -tags integration -covermode=atomic -coverpkg=./internal/... -coverprofile=$(COVER_DIR)/integration.out ./...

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
