# Makefile for golang-htcondor

.PHONY: help
help: ## Display this help message
	@echo "golang-htcondor - Makefile targets:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -X github.com/htcondor/golang-htcondor/version.Version=$(VERSION) \
           -X github.com/htcondor/golang-htcondor/version.Commit=$(COMMIT)

# This is a multi-module repo (no committed go.work — the workspace is dev-local):
#   .            -> github.com/htcondor/golang-htcondor         (core library + daemon framework)
#   ./webapi     -> github.com/htcondor/golang-htcondor/webapi  (web server, OAuth2 issuer, MCP, UI)
#   ./localcredmon -> .../golang-htcondor/localcredmon          (local credential monitor daemon)
#   ./siteagent    -> .../golang-htcondor/siteagent             (site agent protocol, agent and GAHP)
# Each nested module carries a `replace ... => ../`, so it builds standalone. The
# build/test targets fan out over the modules, running go in each directory with
# GOWORK=off so a developer's local go.work never changes the result.
APP_MODULE_DIRS := . webapi localcredmon siteagent

.PHONY: build
build: build-jupyter-helper ## Build all modules with embedded version info + embedded JupyterLab helper
	@echo "Building all modules (version=$(VERSION) commit=$(COMMIT)) with -tags embed_jupyter_helper..."
	@for dir in $(APP_MODULE_DIRS); do \
		echo "==> build $$dir"; \
		(cd $$dir && GOWORK=off go build -v -tags embed_jupyter_helper -ldflags "$(LDFLAGS)" ./...) || exit 1; \
	done

# --- HTCondor docs (MCP reference content) -------------------------------
#
# A subset of the upstream HTCondor RST docs is embedded into the api
# binary so the MCP server can answer "what attribute is this?" /
# "what does this submit command do?" / "which config macro controls
# X?" without an external lookup. The source tree is expected at
# reference/htcondor (cloned via stage-condor-docs below).
#
# The stage is fast and idempotent; the build-prod / Dockerfile.release
# targets call it before invoking go build with -tags embed_condor_docs.
CONDOR_DOCS_SRC ?= reference/htcondor/docs
CONDOR_DOCS_DST := webapi/condordocs/dist
HTCONDOR_GIT_URL ?= https://github.com/htcondor/htcondor.git
HTCONDOR_GIT_REF ?= main

.PHONY: fetch-condor-docs
fetch-condor-docs: ## Clone or update reference/htcondor (only if missing)
	@if [ ! -d reference/htcondor/.git ]; then \
		echo "Cloning HTCondor source from $(HTCONDOR_GIT_URL) ($(HTCONDOR_GIT_REF))..."; \
		mkdir -p reference; \
		git clone --depth 1 --branch $(HTCONDOR_GIT_REF) $(HTCONDOR_GIT_URL) reference/htcondor; \
	else \
		echo "Reusing existing reference/htcondor checkout"; \
	fi

.PHONY: stage-condor-docs
stage-condor-docs: ## Stage curated HTCondor RST docs into $(CONDOR_DOCS_DST) for embedding (fetches them if missing)
	@if [ ! -d "$(CONDOR_DOCS_SRC)" ] && [ "$(CONDOR_DOCS_SRC)" = "reference/htcondor/docs" ]; then \
		$(MAKE) --no-print-directory fetch-condor-docs || exit 1; \
	fi
	@if [ ! -d "$(CONDOR_DOCS_SRC)" ]; then \
		echo "ERROR: $(CONDOR_DOCS_SRC) not found. Run 'make fetch-condor-docs' or set CONDOR_DOCS_SRC."; \
		exit 1; \
	fi
	@echo "Staging HTCondor docs from $(CONDOR_DOCS_SRC) -> $(CONDOR_DOCS_DST)..."
	@rm -rf $(CONDOR_DOCS_DST)
	@mkdir -p $(CONDOR_DOCS_DST)/config $(CONDOR_DOCS_DST)/submit
	@cp $(CONDOR_DOCS_SRC)/classad-attributes/job-classad-attributes.rst $(CONDOR_DOCS_DST)/job-attributes.rst
	@cp $(CONDOR_DOCS_SRC)/classad-attributes/machine-classad-attributes.rst $(CONDOR_DOCS_DST)/machine-attributes.rst
	@# The submit commands live in htcondor-jdl.rst; condor_submit.rst has
	@# only the command-line flags. Refs older than that split have no
	@# htcondor-jdl.rst and keep the commands in condor_submit.rst.
	@cp $(CONDOR_DOCS_SRC)/man-pages/condor_submit.rst $(CONDOR_DOCS_DST)/submit/condor_submit.rst
	@if [ -f $(CONDOR_DOCS_SRC)/man-pages/htcondor-jdl.rst ]; then \
		cp $(CONDOR_DOCS_SRC)/man-pages/htcondor-jdl.rst $(CONDOR_DOCS_DST)/submit/htcondor-jdl.rst; \
	fi
	@# Skip configuration-macros.rst itself — the upstream "all" page is
	@# a Sphinx-time aggregation of generated content and is empty in
	@# the source tree. The per-subsystem files under
	@# admin-manual/configuration/ are the actual definitions.
	@for f in $(CONDOR_DOCS_SRC)/admin-manual/configuration/*.rst; do \
		base=$$(basename $$f); \
		if [ "$$base" = "all.rst" ] || [ "$$base" = "index.rst" ]; then continue; fi; \
		cp "$$f" "$(CONDOR_DOCS_DST)/config/$$base"; \
	done
	@echo "Staged docs:"
	@ls -1 $(CONDOR_DOCS_DST) | sed 's|^|  |'

.PHONY: clean-condor-docs
clean-condor-docs: ## Remove staged HTCondor doc artifacts
	rm -rf $(CONDOR_DOCS_DST)
	@mkdir -p $(CONDOR_DOCS_DST)
	@touch $(CONDOR_DOCS_DST)/.keep

# --- Frontend (Web UI) ---
#
# The Next.js app lives under frontend/ and is built into a static export
# (frontend/out). For production we copy that into httpserver/webui/dist
# and rebuild the Go binary with -tags embed_frontend so the SPA is
# embedded into the binary.

FRONTEND_DIR := webapi/frontend
WEBUI_DIST   := webapi/httpserver/webui/dist

.PHONY: frontend-install
frontend-install: ## Install frontend npm dependencies
	cd $(FRONTEND_DIR) && npm install

# npm writes node_modules/.package-lock.json on every install, so it is
# newer than package-lock.json exactly when node_modules matches it.
FRONTEND_DEPS := $(FRONTEND_DIR)/node_modules/.package-lock.json

$(FRONTEND_DEPS): $(FRONTEND_DIR)/package.json $(FRONTEND_DIR)/package-lock.json
	cd $(FRONTEND_DIR) && npm ci
	@touch $@

.PHONY: dev-frontend
dev-frontend: $(FRONTEND_DEPS) ## Run Next.js dev server (proxies /api to Go on :8080)
	cd $(FRONTEND_DIR) && npm run dev

# --- JupyterLab tunnel helper ----------------------------------------------
#
# The helper runs *inside* the JupyterLab job sandbox on the execute node, so
# it must match that machine's GOOS+GOARCH — not the API server's host arch.
# Go cross-compiles trivially (CGO_ENABLED=0, no libc), so we just build all
# the relevant target tuples every time and let the API server's submit
# handler pick the right one at submit time based on the requirements
# expression / inferred slot platform.
#
# Targets are fixed below; add a row to JUPYTER_HELPER_TARGETS to extend.
# Each target produces dist/htcondor-jupyter-helper-<goos>-<goarch>, which
# the api binary's embed.FS picks up under the embed_jupyter_helper tag.
JUPYTER_HELPER_TARGETS := \
	linux/amd64 \
	linux/arm64 \
	darwin/arm64
JUPYTER_HELPER_EMBED_DIR := webapi/httpserver/jupyterhelperbin/dist

.PHONY: build-jupyter-helper
build-jupyter-helper: ## Cross-compile the JupyterLab tunnel helper for every target in JUPYTER_HELPER_TARGETS
	@mkdir -p bin $(JUPYTER_HELPER_EMBED_DIR)
	@for target in $(JUPYTER_HELPER_TARGETS); do \
		goos=$${target%/*}; \
		goarch=$${target#*/}; \
		out="$(CURDIR)/$(JUPYTER_HELPER_EMBED_DIR)/htcondor-jupyter-helper-$$goos-$$goarch"; \
		echo "Building $$out for $$goos/$$goarch..."; \
		(cd webapi && GOOS=$$goos GOARCH=$$goarch CGO_ENABLED=0 GOWORK=off go build \
			-ldflags "$(LDFLAGS)" \
			-o "$$out" \
			./cmd/htcondor-jupyter-helper) || exit 1; \
	done
	@echo "Embed-staged helpers in $(JUPYTER_HELPER_EMBED_DIR):"
	@ls -1 $(JUPYTER_HELPER_EMBED_DIR)/htcondor-jupyter-helper-* 2>/dev/null | sed 's|^|  |' || true

# Site agent builds: static, stripped, one per target, named as the API
# server looks for them (htcondor-site-agent-<os>-<arch>). Copy them to
# HTTP_API_SITE_AGENT_DIR, or `make embed-site-agent` and build the
# server with -tags embed_site_agent.
SITE_AGENT_TARGETS := \
	linux/amd64 \
	linux/arm64
SITE_AGENT_DIST := bin/site-agent
SITE_AGENT_EMBED_DIR := webapi/httpserver/siteagent_builds

.PHONY: build-site-agent
build-site-agent: ## Cross-compile the site agent for every target in SITE_AGENT_TARGETS into bin/site-agent
	@mkdir -p $(SITE_AGENT_DIST)
	@for target in $(SITE_AGENT_TARGETS); do \
		goos=$${target%/*}; \
		goarch=$${target#*/}; \
		out="$(CURDIR)/$(SITE_AGENT_DIST)/htcondor-site-agent-$$goos-$$goarch"; \
		echo "Building $$out..."; \
		(cd siteagent && GOOS=$$goos GOARCH=$$goarch CGO_ENABLED=0 GOWORK=off go build -trimpath \
			-ldflags "-s -w -X github.com/htcondor/golang-htcondor/siteagent/agent.Version=$(VERSION)" \
			-o "$$out" ./cmd/htcondor-site-agent) || exit 1; \
	done

# Command-line client builds (webapi/cmd/htcondor-api-client): the token
# and ssh commands without the server, which /install.sh and
# /install-ssh.sh hand to users' own machines -- laptops as well as login
# nodes, so darwin too. Named as the API server looks for them
# (htcondor-api-client-<os>-<arch>). Copy them to HTTP_API_CLIENT_DIR, or
# `make embed-client` and build the server with -tags embed_client.
CLIENT_TARGETS := \
	linux/amd64 \
	linux/arm64 \
	darwin/amd64 \
	darwin/arm64
CLIENT_DIST := bin/client
CLIENT_EMBED_DIR := webapi/httpserver/client_builds

.PHONY: build-client
build-client: ## Cross-compile the command-line client for every target in CLIENT_TARGETS into bin/client
	@mkdir -p $(CLIENT_DIST)
	@for target in $(CLIENT_TARGETS); do \
		goos=$${target%/*}; \
		goarch=$${target#*/}; \
		out="$(CURDIR)/$(CLIENT_DIST)/htcondor-api-client-$$goos-$$goarch"; \
		echo "Building $$out..."; \
		(cd webapi && GOOS=$$goos GOARCH=$$goarch CGO_ENABLED=0 GOWORK=off go build -trimpath \
			-ldflags "-s -w -X github.com/htcondor/golang-htcondor/version.Version=$(VERSION)" \
			-o "$$out" ./cmd/htcondor-api-client) || exit 1; \
	done

.PHONY: embed-client
embed-client: build-client ## Stage gzipped client builds for a server built with -tags embed_client
	@for f in $(CLIENT_DIST)/htcondor-api-client-*; do \
		gzip -9 -n -c "$$f" > "$(CLIENT_EMBED_DIR)/$$(basename $$f).gz" || exit 1; \
	done
	@ls -l $(CLIENT_EMBED_DIR)/*.gz

# The site GAHP, which HTCondor's gridmanager runs for `grid_resource =
# batch site` jobs (SITE_GAHP). It runs on the access point, so it is built
# for the package's own platform: linux and PKG_ARCH.
SITE_GAHP_GOOS ?= linux
SITE_GAHP_BINARY = bin/siteagent_gahp-$(SITE_GAHP_GOOS)-$(PKG_ARCH)

.PHONY: build-site-gahp
build-site-gahp: ## Build siteagent_gahp for SITE_GAHP_GOOS (linux) and PKG_ARCH into bin/
	@mkdir -p bin
	@echo "Building $(SITE_GAHP_BINARY)..."
	@cd siteagent && GOOS=$(SITE_GAHP_GOOS) GOARCH=$(PKG_ARCH) CGO_ENABLED=0 GOWORK=off go build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" \
		-o "$(CURDIR)/$(SITE_GAHP_BINARY)" ./cmd/siteagent_gahp

.PHONY: embed-site-agent
embed-site-agent: build-site-agent ## Stage gzipped site agent builds for a server built with -tags embed_site_agent
	@for f in $(SITE_AGENT_DIST)/htcondor-site-agent-*; do \
		gzip -9 -n -c "$$f" > "$(SITE_AGENT_EMBED_DIR)/$$(basename $$f).gz" || exit 1; \
	done
	@ls -l $(SITE_AGENT_EMBED_DIR)/*.gz

.PHONY: build-frontend
build-frontend: $(FRONTEND_DEPS) ## Build Next.js static export into frontend/out (installs npm dependencies if needed)
	cd $(FRONTEND_DIR) && NODE_ENV=production npm run build

# More build tags for build-prod. rpm-prod adds package_rpm, which makes
# HTTP_API_SITE_AGENT_DIR default to where the RPM installs the agent builds.
PROD_EXTRA_TAGS ?=

.PHONY: build-prod
build-prod: build-frontend build-jupyter-helper stage-condor-docs ## Build htcondor-api with embedded frontend + JupyterLab helper + HTCondor docs
	@echo "Staging frontend export into $(WEBUI_DIST)..."
	rm -rf $(WEBUI_DIST)
	cp -r $(FRONTEND_DIR)/out $(WEBUI_DIST)
	@echo "Building htcondor-api with -tags embed_frontend,embed_jupyter_helper,embed_condor_docs $(PROD_EXTRA_TAGS)..."
	mkdir -p bin
	cd webapi && CGO_ENABLED=0 GOWORK=off go build -tags "embed_frontend embed_jupyter_helper embed_condor_docs $(PROD_EXTRA_TAGS)" -ldflags "$(LDFLAGS)" -o $(CURDIR)/bin/htcondor-api ./cmd/htcondor-api
	@echo "Built bin/htcondor-api"

.PHONY: clean-frontend
clean-frontend: ## Remove frontend build artifacts
	rm -rf $(FRONTEND_DIR)/out $(FRONTEND_DIR)/.next $(WEBUI_DIST)/*
	@touch $(WEBUI_DIST)/.keep

.PHONY: clean-jupyter-helper
clean-jupyter-helper: ## Remove staged JupyterLab helper artifacts
	rm -f $(JUPYTER_HELPER_EMBED_DIR)/htcondor-jupyter-helper-*
	@touch $(JUPYTER_HELPER_EMBED_DIR)/.keep

DEMO_LISTEN ?= :8080

.PHONY: demo
demo: build-prod ## Run htcondor-api in demo mode (rebuilds with embedded UI first)
	@echo "Starting demo server on $(DEMO_LISTEN)..."
	bin/htcondor-api -demo -listen $(DEMO_LISTEN)

.PHONY: test
test: ## Run all tests across every module
	@echo "Running tests..."
	@for dir in $(APP_MODULE_DIRS); do \
		echo "==> test $$dir"; \
		(cd $$dir && GOWORK=off go test -v ./...) || exit 1; \
	done

.PHONY: test-integration
test-integration: ## Run integration tests (requires HTCondor)
	@echo "Running integration tests..."
	@echo "Note: This requires HTCondor to be installed"
	@for dir in $(APP_MODULE_DIRS); do \
		echo "==> test-integration $$dir"; \
		(cd $$dir && GOWORK=off go test -v -tags=integration -timeout=5m ./...) || exit 1; \
	done

.PHONY: test-race
test-race: ## Run tests with race detector
	@echo "Running tests with race detector..."
	@for dir in $(APP_MODULE_DIRS); do \
		echo "==> test-race $$dir"; \
		(cd $$dir && GOWORK=off go test -v -race ./...) || exit 1; \
	done

.PHONY: vet
vet: ## Run go vet on every module
	@echo "Running go vet..."
	@for dir in $(APP_MODULE_DIRS); do \
		echo "==> vet $$dir"; \
		(cd $$dir && GOWORK=off go vet ./...) || exit 1; \
	done

.PHONY: test-cover
test-cover: ## Run tests with coverage
	@echo "Running tests with coverage..."
	go test -v -coverprofile=coverage.out -covermode=atomic ./...
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

.PHONY: lint
lint: ## Run golangci-lint on every module
	@echo "Running linter..."
	@for dir in $(APP_MODULE_DIRS); do \
		echo "==> lint $$dir"; \
		(cd $$dir && GOWORK=off golangci-lint run) || exit 1; \
	done

.PHONY: lint-fix
lint-fix: ## Run golangci-lint and auto-fix issues on every module
	@echo "Running linter with auto-fix..."
	@for dir in $(APP_MODULE_DIRS); do \
		echo "==> lint-fix $$dir"; \
		(cd $$dir && GOWORK=off golangci-lint run --fix) || exit 1; \
	done

.PHONY: fmt
fmt: ## Format code with gofmt
	@echo "Formatting code..."
	gofmt -s -w .

.PHONY: docs-nav
docs-nav: ## Regenerate docs/nav.json from the documentation tree
	@echo "Generating docs/nav.json..."
	go run ./internal/docsmeta/cmd/docsnav

.PHONY: docs-check
docs-check: ## Validate docs front matter, links and nav.json
	@echo "Checking documentation tree..."
	go test ./internal/docsmeta/

.PHONY: docs-images
docs-images: $(FRONTEND_DEPS) ## Redraw the pictures in docs/images from the app itself
	@echo "Redrawing docs/images..."
	@echo "  the export must be built and served at :3100 first:"
	@echo "    cd $(FRONTEND_DIR) && npm run build && npx serve out -l 3100"
	cd $(FRONTEND_DIR) && DOCS_IMAGES=1 npx playwright test docsimages

.PHONY: knobs
knobs: ## Regenerate the knob accessors and the configuration reference from knobs.yaml
	@echo "Generating webapi/knobs/knobs_gen.go and the generated region of docs/operator/config.md..."
	cd webapi/knobs && go generate ./...

.PHONY: imports
imports: ## Organize imports with goimports
	@echo "Organizing imports..."
	goimports -w .

.PHONY: tidy
tidy: ## Run go mod tidy on the application modules (core, webapi, localcredmon, siteagent)
	@echo "Tidying application modules..."
	@for dir in $(APP_MODULE_DIRS); do \
		echo "  ==> go mod tidy in $$dir"; \
		(cd $$dir && GOWORK=off go mod tidy) || exit 1; \
	done

.PHONY: tidy-all
tidy-all: ## Run go mod tidy on EVERY module in the repo (app modules, examples, test clients)
	@echo "Tidying every module (excluding reference/, node_modules/, build caches)..."
	@find . -name go.mod \
		-not -path './.gocache/*' -not -path './.gotmp/*' \
		-not -path './reference/*' -not -path '*/node_modules/*' \
		-not -path './build/*' | sort | while read -r mod; do \
		dir=$$(dirname "$$mod"); \
		echo "  ==> go mod tidy in $$dir"; \
		(cd "$$dir" && GOWORK=off go mod tidy) || exit 1; \
	done

.PHONY: tidy-check
tidy-check: ## Fail if any module's go.mod/go.sum is not tidy (run `make tidy-all` to fix)
	@echo "Verifying every module is tidy..."
	@$(MAKE) --no-print-directory tidy-all >/dev/null
	@if ! git diff --quiet -- '*go.mod' '*go.sum'; then \
		echo "ERROR: go.mod/go.sum is out of date. Run 'make tidy-all' and commit the result:"; \
		git --no-pager diff --stat -- '*go.mod' '*go.sum'; \
		exit 1; \
	fi
	@echo "All modules tidy."

.PHONY: verify
verify: ## Verify dependencies
	@echo "Verifying dependencies..."
	go mod verify

.PHONY: clean
clean: clean-frontend clean-condor-docs ## Clean build artifacts and coverage files
	@echo "Cleaning..."
	rm -f coverage.out coverage.html
	rm -rf bin
	find . -name "*.test" -delete
	find examples -type f -executable -delete

.PHONY: examples
examples: ## Build all examples
	@echo "Building examples..."
	@# The example modules are standalone (own go.mod + replace => ../..) and
	@# are not part of the root go.work, so build them with the workspace off.
	cd examples/basic && GOWORK=off go build -v
	cd examples/file_transfer_demo && GOWORK=off go build -v
	cd examples/param_defaults_demo && GOWORK=off go build -v
	cd examples/queue_demo && GOWORK=off go build -v

.PHONY: pre-commit
pre-commit: ## Run pre-commit hooks on all files
	@echo "Running pre-commit hooks..."
	pre-commit run --all-files

.PHONY: pre-commit-install
pre-commit-install: ## Install pre-commit hooks
	@echo "Installing pre-commit hooks..."
	pip install pre-commit
	pre-commit install

.PHONY: ci
ci: tidy fmt lint test ## Run all CI checks locally
	@echo "All CI checks passed!"

.PHONY: all
all: tidy fmt lint test build examples ## Run all checks and build everything
	@echo "Build complete!"

# Docker targets
DOCKER_IMAGE ?= golang-htcondor:dev
DOCKER_PLATFORM ?= linux/arm64,linux/amd64

.PHONY: docker-build
docker-build: ## Build Docker image
	@echo "Building Docker image..."
	docker build -t $(DOCKER_IMAGE) .

.PHONY: docker-build-multiarch
docker-build-multiarch: ## Build multi-architecture Docker image
	@echo "Building multi-architecture Docker image..."
	docker buildx build --platform $(DOCKER_PLATFORM) -t $(DOCKER_IMAGE) .

.PHONY: docker-test
docker-test: ## Run tests inside Docker container
	@echo "Running tests inside Docker container..."
	docker build -t $(DOCKER_IMAGE) .
	docker run --rm -v $(PWD):/workspace -w /workspace $(DOCKER_IMAGE) \
		/bin/sh -c 'for d in . webapi localcredmon siteagent; do (cd $$d && GOWORK=off go test -v ./...) || exit 1; done'

.PHONY: docker-test-integration
docker-test-integration: ## Run integration tests inside Docker container with HTCondor
	@echo "Running integration tests inside Docker container..."
	docker build -t $(DOCKER_IMAGE) .
	docker run --rm --privileged -v $(PWD):/workspace -w /workspace $(DOCKER_IMAGE) /bin/bash -c "\
		sudo condor_master && \
		sleep 5 && \
		cd webapi && GOWORK=off go test -v -tags=integration -timeout=5m ./httpserver/"

.PHONY: docker-shell
docker-shell: ## Start interactive shell in Docker container
	@echo "Starting Docker shell..."
	docker build -t $(DOCKER_IMAGE) .
	docker run --rm -it -v $(PWD):/workspace -w /workspace $(DOCKER_IMAGE) /bin/bash

.PHONY: docker-clean
docker-clean: ## Remove Docker image
	@echo "Removing Docker image..."
	docker rmi $(DOCKER_IMAGE) || true

# --- RPM packaging -------------------------------------------------------
#
# `make rpm` packages an ALREADY BUILT binary; it does not build one. A
# release RPM must contain the production binary, with the frontend, the
# HTCondor docs and the JupyterLab helpers embedded (see build-prod), and
# quietly packaging a plain `go build` output would produce an RPM that
# installs and then serves no web UI.

NFPM       ?= nfpm
PKG_BINARY ?= bin/htcondor-api
# Where the payload is assembled for nfpm. Deliberately NOT derived from
# PKG_DIR and deliberately not overridable: nfpm globs contents.src literally
# (it expands environment variables in scalar fields but not there), so this
# path is spelled out in packaging/nfpm.yaml and the two must agree. Tying it
# to PKG_DIR meant that overriding the output directory -- which is exactly
# what the release workflow does -- staged the binary somewhere nfpm never
# looked, and left the previous run's staging tree to be packaged instead.
PKG_STAGE  := packaging/staging
PKG_ARCH   ?= $(shell go env GOARCH)
PKG_DIR    ?= dist
PKG_MAINTAINER ?= Brian Bockelman <bbockelman@morgridge.org>
PKG_VENDOR     ?= HTCondor / PATh
# The site agent builds the RPM ships as files in its own directory, one per
# SITE_AGENT_TARGETS entry, whatever the package's own architecture: a login
# node of either kind may ask for one. Release tarballs carry them embedded
# in the binary instead (-tags embed_site_agent).
PKG_SITE_AGENT_DIR ?= $(SITE_AGENT_DIST)
# The command-line client builds, likewise one per CLIENT_TARGETS entry.
PKG_CLIENT_DIR ?= $(CLIENT_DIST)
# The site GAHP the RPM installs as /usr/libexec/condor/siteagent_gahp: a
# linux build for PKG_ARCH (make build-site-gahp).
PKG_SITE_GAHP ?= $(SITE_GAHP_BINARY)

.PHONY: rpm
rpm: ## Build an RPM from a prebuilt binary (PKG_BINARY, PKG_ARCH=amd64|arm64), the site agent builds (PKG_SITE_AGENT_DIR), the client builds (PKG_CLIENT_DIR) and the site GAHP (PKG_SITE_GAHP)
	@command -v $(NFPM) >/dev/null 2>&1 || { \
		echo "nfpm not found. Build the pinned version:"; \
		echo "  (cd .github/tools && GOWORK=off go build -o \"$$HOME/go/bin/nfpm\" github.com/goreleaser/nfpm/v2/cmd/nfpm)"; \
		echo "or point NFPM at one you already have: make rpm NFPM=/path/to/nfpm"; \
		exit 1; }
	@test -f "$(PKG_BINARY)" || { \
		echo "No binary at $(PKG_BINARY)."; \
		echo "Build one first (make rpm-prod builds it), or set PKG_BINARY."; \
		exit 1; }
	@grep -qaF /usr/share/htcondor-api/site-agent "$(PKG_BINARY)" || { \
		echo "$(PKG_BINARY) was not built with -tags package_rpm, so it would not"; \
		echo "find the site agent builds this package installs."; \
		echo "Build it with make rpm-prod, or make build-prod PROD_EXTRA_TAGS=package_rpm."; \
		exit 1; }
	@for target in $(SITE_AGENT_TARGETS); do \
		f="$(PKG_SITE_AGENT_DIR)/htcondor-site-agent-$${target%/*}-$${target#*/}"; \
		test -f "$$f" || { \
			echo "No site agent build at $$f."; \
			echo "Build them first (make build-site-agent), or set PKG_SITE_AGENT_DIR."; \
			exit 1; }; \
	done
	@for target in $(CLIENT_TARGETS); do \
		f="$(PKG_CLIENT_DIR)/htcondor-api-client-$${target%/*}-$${target#*/}"; \
		test -f "$$f" || { \
			echo "No client build at $$f."; \
			echo "Build them first (make build-client), or set PKG_CLIENT_DIR."; \
			exit 1; }; \
	done
	@test -f "$(PKG_SITE_GAHP)" || { \
		echo "No site GAHP at $(PKG_SITE_GAHP)."; \
		echo "Build it first (make build-site-gahp PKG_ARCH=$(PKG_ARCH)), or set PKG_SITE_GAHP."; \
		exit 1; }
	@rm -rf $(PKG_STAGE) && mkdir -p $(PKG_STAGE)/site-agent
	@cp $(PKG_BINARY) $(PKG_STAGE)/htcondor-api
	@cp $(PKG_SITE_AGENT_DIR)/htcondor-site-agent-* $(PKG_STAGE)/site-agent/
	@mkdir -p $(PKG_STAGE)/client
	@cp $(PKG_CLIENT_DIR)/htcondor-api-client-* $(PKG_STAGE)/client/
	@cp $(PKG_SITE_GAHP) $(PKG_STAGE)/siteagent_gahp
	# nfpm writes to --target as a FILE unless the path is an existing
	# directory, so this has to exist before it runs rather than be left to
	# whoever ran make.
	@mkdir -p $(PKG_DIR)
	@set -e; \
	set -- $$(packaging/rpm-version.sh "$(VERSION)"); \
	PKG_VERSION=$$1; PKG_RELEASE=$$2; \
	echo "Packaging $(PKG_BINARY) as htcondor-api $$PKG_VERSION-$$PKG_RELEASE ($(PKG_ARCH))..."; \
	PKG_VERSION=$$PKG_VERSION PKG_RELEASE=$$PKG_RELEASE \
	PKG_ARCH=$(PKG_ARCH) PKG_BINARY=$(PKG_BINARY) \
	PKG_MAINTAINER="$(PKG_MAINTAINER)" PKG_VENDOR="$(PKG_VENDOR)" \
		$(NFPM) package --config packaging/nfpm.yaml --packager rpm --target $(PKG_DIR)
	@ls -1 $(PKG_DIR)/*.rpm

.PHONY: rpm-prod
rpm-prod: build-site-agent build-client build-site-gahp ## Build the production binary, the site agents, the clients and the site GAHP, then package them
	@$(MAKE) build-prod PROD_EXTRA_TAGS=package_rpm
	@$(MAKE) rpm PKG_BINARY=bin/htcondor-api
