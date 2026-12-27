# The checks CI runs (.github/workflows/go.yml), each as one command.
# `make check` is the one to run before opening a pull request. Nothing here
# needs installing beyond Go and make: every target is a `go` command, written
# out in CONTRIBUTING.md for a machine without make.

# The linter runs at the version CI pins, read from the workflow so there is
# one place to change it.
GOLANGCI_LINT_VERSION := $(shell sed -n 's/^ *version: \(v[0-9][0-9.]*\)$$/\1/p' .github/workflows/go.yml)
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

.DEFAULT_GOAL := help

.PHONY: help
help: ## List the targets.
	@awk -F ':.*## ' '/^[a-z-]+:.*## / { printf "  make %-14s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

.PHONY: check
check: fmt-check vet test lint ## Everything CI's lint and test jobs check, without the race detector.

.PHONY: build
build: ## Build ./merge-queue.
	go build -o merge-queue ./cmd/merge-queue

.PHONY: test
test: ## Every test, about 20 seconds.
	go test ./...

.PHONY: test-short
test-short: ## The tests without the two sweeps of the queue's logic.
	go test -short ./...

.PHONY: test-race
test-race: ## Every test under the race detector, as CI runs them. Needs a C compiler.
	go test -race ./...

.PHONY: vet
vet:
	go vet ./...

.PHONY: fmt
fmt: ## Format the code.
	gofmt -w .

.PHONY: fmt-check
fmt-check:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then \
		echo "not formatted (run make fmt):"; echo "$$unformatted"; exit 1; fi

.PHONY: lint
lint: ## golangci-lint (.golangci.yml) at the version CI pins; the first run builds it.
	@test -n "$(GOLANGCI_LINT_VERSION)" || { echo "found no golangci-lint version in .github/workflows/go.yml"; exit 1; }
	$(GOLANGCI_LINT) run

.PHONY: update-golden
update-golden: ## Rewrite the golden plans and the configuration reference; then read the diff.
	go test ./internal/domain -update
	go test ./internal/config -run TestTheReferenceIsCurrent -update

.PHONY: release-check
release-check: ## release/ matches what this source builds.
	scripts/release-files.sh --check
