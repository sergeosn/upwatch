.DEFAULT_GOAL := help

BIN           := bin/upwatch
GOLANGCI_LINT ?= golangci-lint

.PHONY: help build run test lint fmt

help: ## List available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build the binary into bin/upwatch
	go build -trimpath -o $(BIN) ./cmd/upwatch

run: build ## Build and run the local binary (pass arguments with ARGS=...)
	./$(BIN) $(ARGS)

test: ## Run unit tests with the race detector
	go test -race -count=1 -shuffle=on ./...

lint: ## Run golangci-lint (v2, config .golangci.yml)
	$(GOLANGCI_LINT) run ./...

fmt: ## Format code with gofumpt and goimports
	$(GOLANGCI_LINT) fmt ./...
