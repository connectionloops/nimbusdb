# Everyday commands for NimbusDb. `make` lists them; CI runs the same targets.

# Container command line. CI sets it explicitly, because its machines have both.
ENGINE ?= $(shell command -v docker >/dev/null 2>&1 && echo docker || echo podman)
COMPOSE = $(ENGINE) compose -f compose.yaml $(if $(COVER),-f deploy/compose/coverage.yaml)

# Server image under test. Set NIMBUS_IMAGE to test a ready-made image; otherwise `make up` builds this checkout.
# The image is named after the compose project, as in compose.yaml, so two checkouts do not use each other's image.
DEV_IMAGE = localhost/$(or $(COMPOSE_PROJECT_NAME),nimbusdb):dev
BUILD = $(if $(NIMBUS_IMAGE),,image)

# Pinned tools, run through Go so that nobody has to install them.
GOLANGCI_LINT = github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
GOVULNCHECK = golang.org/x/vuln/cmd/govulncheck@v1.11.0
ACTIONLINT = github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

# At most 8 tests at the same time. Go would run one for each CPU, but each has containers of its own, and the virtual machine
# they run in on a Mac is smaller than the Mac.
PARALLEL ?= $(shell n=$$(getconf _NPROCESSORS_ONLN); [ "$$n" -lt 8 ] && echo "$$n" || echo 8)
E2E = cd e2e && E2E_CONTAINER_CLI=$(ENGINE) NIMBUS_IMAGE=$(or $(NIMBUS_IMAGE),$(DEV_IMAGE)) go test -count=1 -p 1 -parallel $(PARALLEL) -timeout 30m
# Without containers: the harness skips what needs them here, and `make e2e` runs that part.
E2E_UNIT = cd e2e && E2E_CONTAINER_CLI=none go test ./harness/ ./load/

.DEFAULT_GOAL := help
.PHONY: help build test cover bench lint vuln image up down e2e e2e-stress e2e-perf e2e-resilience ci

help: ## List the targets
	@awk -F ':.*## ' '/^[a-z0-9-]+:.*## / { printf "  %-16s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

build: ## Build the server into bin/nimbusdb
	go build -trimpath -o bin/nimbusdb .

test: ## Run the unit tests, including those of the end-to-end tools
	go test ./...
	$(E2E_UNIT)

cover: ## Run the unit tests with the race detector; fail below 100% statement coverage
	go test -race -coverprofile=coverage.out ./...
	@go tool cover -func=coverage.out | awk '$$3 != "100.0%" { print } END { exit $$3 != "100.0%" }' \
		|| { echo 'Coverage is below 100%. See: go tool cover -html=coverage.out'; exit 1; }
	$(E2E_UNIT) -race

bench: ## Run the Go benchmarks
	go test -run='^$$' -bench=. -benchmem ./...

lint: ## Check Go code, workflows, scripts and the links in the docs (needs shellcheck)
	go run $(GOLANGCI_LINT) run ./...
	cd e2e && go run $(GOLANGCI_LINT) run ./...
	go run $(ACTIONLINT)
	shellcheck .github/scripts/*.sh deploy/*/*.sh
	.github/scripts/next-version_test.sh
	.github/scripts/check-images.sh
	.github/scripts/check-links_test.sh
	.github/scripts/check-links.sh

vuln: ## Look for known vulnerabilities in code that is really called
	go run $(GOVULNCHECK) ./...
	cd e2e && go run $(GOVULNCHECK) -test ./...

image: ## Build the server image from this checkout (COVER=1 records coverage)
	$(ENGINE) build $(if $(findstring podman,$(ENGINE)),--format docker) $(if $(COVER),--build-arg COVER=1) -t $(DEV_IMAGE) .

up: $(BUILD) ## Start the local stack and wait until it is ready (COMPOSE_PROFILES=metrics adds Prometheus)
	$(if $(COVER),mkdir -p .coverage && chmod 777 .coverage) # the container runs as another user
	$(COMPOSE) up --detach --no-build
	@deploy/compose/wait-ready.sh || { $(COMPOSE) ps --all; $(COMPOSE) logs --tail 20 nimbusdb; exit 1; }

down: ## Stop the local stack and delete its data
	$(COMPOSE) --profile metrics down --volumes --remove-orphans

e2e: up ## Run the functional and consistency end-to-end tests against the local stack
	$(E2E) ./harness/ ./functional/ ./consistency/

e2e-stress: up ## Run the stress tests (E2E_STRESS_DURATION=1m)
	$(E2E) -v ./stress/

e2e-perf: up ## Measure throughput and latency (settings: e2e/README.md)
	$(E2E) -v ./performance/

e2e-resilience: $(BUILD) ## Run the outage and recovery tests, which start containers of their own
	$(E2E) ./resilience/

ci: lint vuln cover e2e e2e-resilience e2e-stress ## Run everything a pull request has to pass
