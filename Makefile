NAME    ?= errant
MODULE  ?= github.com/xenos76/errant

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X $(MODULE)/internal/cli.Version=$(VERSION)
BIN     := dist/$(NAME)

CGO_ENABLED ?= 0

.PHONY: help build docs test test-stress cover cover-text cover-html cover-check \
	lint fix vulncheck tidy vendor goreleaser-test-release bump \
	signed-commit signed-tag bump-signed

help: ## list makefile targets
	@awk 'BEGIN {FS = ":.*## "; printf "Targets:\n"} /^[a-zA-Z0-9_.-]+:.*## / {printf "  %-24s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## build the CLI into dist/
	mkdir -p dist
	CGO_ENABLED=$(CGO_ENABLED) go build -ldflags "$(LDFLAGS)" -o $(BIN) .

docs: ## generate HTML Errantfile reference in docs/errantfile-reference.html
	go run ./cmd/errant-docgen

test: ## run unit tests
	go test ./... -count=1

test-stress: ## run tests 20 times in parallel with the race detector
	CGO_ENABLED=1 go test ./... -count=20 -parallel 20 -race

cover: ## write cover.out
	go test ./... -coverprofile=cover.out -covermode=atomic -coverpkg=./...

cover-text: cover ## print func coverage
	go tool cover -func=cover.out

cover-html: cover ## open HTML coverage (green/red per line) in the browser
	go tool cover -html=cover.out

cover-check: cover ## enforce .testcoverage.yml thresholds
	go-test-coverage --config=.testcoverage.yml

lint: ## run golangci-lint
	golangci-lint run ./...

vulncheck: ## run govulncheck
	govulncheck ./...

tidy: ## go mod tidy
	go mod tidy

vendor: ## vendor modules for air-gapped CI
	go mod vendor

fix: ## apply go fix modernizers
	go fix ./...

goreleaser-test-release: ## goreleaser snapshot (no publish, no signing)
	./scripts/goreleaser-test-release.sh

bump: ## commitizen bump (unsigned tag)
	cz bump

signed-commit: ## GPG-sign a commit (opens the editor for the message)
	git commit -S

signed-tag: ## GPG-sign an annotated tag; TAG=0.2.0 is required
	@test -n "$(TAG)" || { echo "TAG is required, e.g. make signed-tag TAG=0.2.0"; exit 1; }
	git tag -s -m "$(TAG)" "$(TAG)"

bump-signed: ## cz bump, then replace the new tag with a GPG-signed tag
	cz bump
	@tag=$$(git describe --tags --abbrev=0) && \
		git tag -f -s -m "$$tag" "$$tag" && \
		echo "signed tag $$tag"
