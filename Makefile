# Makefile for cephctl
# Common Go project interface for day-to-day tasks: build, test, lint, fmt, vet.
#
# cephctl talks to a Ceph cluster over its CLI (optionally via SSH), so it does
# not need to run on the same machine as Ceph. Build targets therefore produce
# binaries for all supported platforms via goreleaser (see .goreleaser.yaml).
#
# Usage: make <target>
# Run `make help` to list all targets.

.PHONY: help build test vet lint fmt fmt-check run clean

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

build: ## Build cephctl for all supported platforms (via goreleaser)
	goreleaser build --snapshot --clean

test: ## Run all tests
	go test ./...

vet: ## Run go vet
	go vet ./...

lint: ## Run golangci-lint
	golangci-lint run ./...

fmt: ## Format all Go source files
	gofmt -w $$(find . -name '*.go' -not -path './vendor/*')

fmt-check: ## Verify all Go source files are formatted
	@test -z "$$(gofmt -l $$(find . -name '*.go' -not -path './vendor/*'))" || { echo "gofmt needed for:"; gofmt -l $$(find . -name '*.go' -not -path './vendor/*'); exit 1; }

run: ## Run cephctl from source (dev)
	go run ./cmd/cephctl

clean: ## Remove build artifacts
	rm -rf dist bin
