GOLANGCI_LINT := $(shell go env GOPATH)/bin/golangci-lint
GOARCH ?= $(shell go env GOARCH)
GOOS ?= $(shell go env GOOS)
NPM ?= npm
NPM_DIST_TAG ?= dev
TYPESCRIPT_DIR := typescript

ifeq ($(GOOS),windows)
GO_BINARY_SUFFIX := .exe
endif

SERVER_BINARY := gitea-pages$(GO_BINARY_SUFFIX)
PREVIEW_BINARY := pages-preview$(GO_BINARY_SUFFIX)
GO_BUILD := CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"
GO_SOURCES := $(shell find cmd internal -type f \( -name '*.go' -o -name '*.html' -o -name '*.js' \))
EXAMPLE_ROOTS := $(wildcard examples/js/*/.pages.yaml examples/static/*/.pages.yaml examples/static/*/index.html)
EXAMPLE_DIRS := $(patsubst %/,%,$(sort $(dir $(EXAMPLE_ROOTS))))
EXAMPLE_FILES := $(shell find $(EXAMPLE_DIRS) -type f \( -name '.pages.yaml' -o -name '*.js' \
	-o -name '*.html' -o -name '*.css' -o -name '*.txt' \) | sort)
RELEASE_FILES := LICENSE LICENSES/MIT.txt README.md README_zh.md configs/gitea-pages.example.yaml \
	typescript/globals.d.ts examples/README.md examples/js/README.md $(EXAMPLE_FILES)

.PHONY: fmt lint lint-fix
fmt: $(GOLANGCI_LINT)
	@"$<" fmt ./...

lint-fix: LINT_FLAGS := --fix
lint lint-fix: $(GOLANGCI_LINT)
	@"$<" run $(LINT_FLAGS) ./...

$(GOLANGCI_LINT):
	@GOBIN="$(dir $@)" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0

.PHONY: release
release: dist/gitea-pages-$(GOOS)-$(GOARCH).tar.gz

dist/gitea-pages-$(GOOS)-$(GOARCH).tar.gz: $(GO_SOURCES) $(RELEASE_FILES) Makefile go.mod go.sum
	@mkdir -p dist
	@GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO_BUILD) -o dist/$(SERVER_BINARY) ./cmd/gitea-pages
	@GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO_BUILD) -o dist/$(PREVIEW_BINARY) ./cmd/pages-preview
	@tar -czf $@ -C dist $(SERVER_BINARY) $(PREVIEW_BINARY) -C .. $(RELEASE_FILES)
	@rm -f dist/$(SERVER_BINARY) dist/$(PREVIEW_BINARY)

$(SERVER_BINARY): $(GO_SOURCES) go.mod go.sum
	@$(GO_BUILD) -o $@ ./cmd/gitea-pages

$(PREVIEW_BINARY): $(GO_SOURCES) go.mod go.sum
	@$(GO_BUILD) -o $@ ./cmd/pages-preview

.PHONY: debug
debug: $(SERVER_BINARY)
	@./$(SERVER_BINARY) -config configs/gitea-pages.local.yaml

.PHONY: test
test:
	@go test -v -coverpkg=./... -coverprofile=coverage.txt ./...

.PHONY: releases
releases:
	@$(MAKE) release GOOS=linux GOARCH=amd64
	@$(MAKE) release GOOS=linux GOARCH=arm64
	@$(MAKE) release GOOS=linux GOARCH=loong64
	@$(MAKE) release GOOS=windows GOARCH=amd64

.PHONY: check-types
check-types:
	@"$(NPM)" exec --yes --package=typescript@5.9.3 -- tsc --strict --noEmit --lib es2022,webworker \
		--allowJs --checkJs --moduleDetection force $(TYPESCRIPT_DIR)/globals.d.ts examples/js/*/app/*.js

.PHONY: publish-types
publish-types:
	@set -eu; \
	if [ -n "$$(git status --porcelain)" ]; then \
		echo "refuse to publish: git worktree is not clean" >&2; \
		exit 1; \
	fi; \
	exact_tag="$$(git describe --tags --exact-match HEAD 2>/dev/null || true)"; \
	if [ -n "$$exact_tag" ]; then \
		version="$${exact_tag#v}"; \
	else \
		base_tag="$$(git describe --tags --abbrev=0 HEAD 2>/dev/null || true)"; \
		if [ -z "$$base_tag" ]; then \
			echo "refuse to publish: no reachable git tag found for HEAD" >&2; \
			exit 1; \
		fi; \
		commit_count="$$(git rev-list --count "$$base_tag"..HEAD)"; \
		short_sha="$$(git rev-parse --short HEAD)"; \
		version="$${base_tag#v}-dev.$$commit_count.$$short_sha"; \
	fi; \
	tmp_dir="$$(mktemp -d)"; \
	trap 'rm -rf "$$tmp_dir"' EXIT INT TERM HUP; \
	cp $(TYPESCRIPT_DIR)/package*.json $(TYPESCRIPT_DIR)/globals.d.ts "$$tmp_dir"/; \
	echo "publishing $(TYPESCRIPT_DIR) version $$version with dist-tag $(NPM_DIST_TAG)"; \
	cd "$$tmp_dir" && \
		"$(NPM)" version --no-git-tag-version --allow-same-version "$$version" && \
		"$(NPM)" publish --tag "$(NPM_DIST_TAG)" --access public

.PHONY: check-examples $(EXAMPLE_DIRS)
check-examples: $(PREVIEW_BINARY)
	@set -e; for dir in $(EXAMPLE_DIRS); do ./$(PREVIEW_BINARY) -check -dir "$$dir"; done

$(EXAMPLE_DIRS): $(PREVIEW_BINARY)
	@./$(PREVIEW_BINARY) -dir "$@" -watch
