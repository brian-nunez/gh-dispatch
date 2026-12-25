TOOLS_DIR := .tools
GOLANGCI_LINT := $(TOOLS_DIR)/golangci-lint

.PHONY: tools fmt fmt-check vet tidy-check lint test build check

tools:
	@./scripts/tools.sh

fmt: tools
	@$(GOLANGCI_LINT) fmt ./...

fmt-check: tools
	@$(GOLANGCI_LINT) fmt --diff ./...

vet:
	@go vet ./...

tidy-check:
	@go mod tidy -diff

lint: tools
	@$(GOLANGCI_LINT) config verify
	@$(GOLANGCI_LINT) run ./...

test:
	@go test -race ./...

build:
	@go build -o gh-dispatch ./cmd/gh-dispatch

check: fmt-check vet tidy-check lint test
