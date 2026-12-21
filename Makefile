.DEFAULT_GOAL := help

DOC_DIR ?= docs/generated

# A value git cannot give is left empty, and buildinfo reports its own
# default for it (dev, unknown).
VERSION    := $(shell git describe --tags 2>/dev/null)
COMMIT     := $(shell git rev-parse --short HEAD 2>/dev/null)
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

BUILDINFO := github.com/agent-fox-dev/parley/internal/buildinfo
LDFLAGS := -ldflags "\
  -X $(BUILDINFO).Version=$(VERSION) \
  -X $(BUILDINFO).Commit=$(COMMIT) \
  -X $(BUILDINFO).BuildTime=$(BUILD_TIME)"

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*##' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*##"}; {printf "  %-16s %s\n", $$1, $$2}'

# parleyd outlines languages other than Go through tree-sitter, which is C, so
# it is built with cgo when a C toolchain is there (and without it, outlining
# Go alone, when none is). parley needs no cgo.
.PHONY: build
build: ## Install the parleyd and parley commands
	go build $(LDFLAGS) -o ./bin/parleyd ./cmd/parleyd
	CGO_ENABLED=0 go install $(LDFLAGS) ./cmd/parley

.PHONY: test
test: ## Run all Go tests
	go test ./... -count=1

.PHONY: coverage
coverage: ## Run all tests with a coverage report
	go test ./... -coverprofile=coverage.txt -covermode=atomic
	go tool cover -func=coverage.txt

# Only the files git tracks: gofmt, unlike the go command, walks into
# directories whose name starts with a dot, such as agent worktrees.
.PHONY: fmt
fmt: ## gofmt all source files in place
	gofmt -l -w $$(git ls-files '*.go')

.PHONY: vet
vet: ## go vet ./...
	go vet ./...

.PHONY: lint
lint: ## Run golangci-lint if installed, otherwise skip
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not installed; skipping (see https://golangci-lint.run)"; \
	fi

.PHONY: check
check: fmt vet lint test ## Run fmt, vet, lint and test - use before committing

# The packages under test/ are harnesses for the acceptance, end-to-end,
# image, performance and upgrade tests, not an API, so they are left out
# like internal/.
.PHONY: doc
doc: ## Generate Go package reference (go doc -all) as text files under docs/generated
	@rm -rf $(DOC_DIR)
	@mkdir -p $(DOC_DIR)
	@mod=$$(go list -m); \
	for p in $$(go list -f '{{if .GoFiles}}{{.ImportPath}}{{end}}' ./... | grep -v -e /internal/ -e /examples/ -e /test/); do \
		rel=$${p#$$mod}; rel=$${rel#/}; out="$(CURDIR)/$(DOC_DIR)/$${rel:-$$(basename $$mod)}.txt"; \
		mkdir -p "$$(dirname "$$out")" && go doc -all "$$p" > "$$out" || exit 1; \
	done
	@echo "package docs written to $(DOC_DIR)"

.PHONY: tidy
tidy: ## go mod tidy
	go mod tidy

.PHONY: clean
clean: ## Remove build output and the coverage profile
	rm -rf build coverage.txt
