PATH := /usr/local/go/bin:$(PATH)
export PATH

.PHONY: test lint vet check dev-up dev-down db-init build tidy demo demo-v2 demo-graph demo-postgres demo-down chart-rules helm-check site site-serve

COMPOSE := docker compose -f deployments/compose.yaml

test: vet
	go test -race -count=1 -p 1 ./...

vet:
	go vet ./...

lint:
	golangci-lint run ./...

check: lint test

# Stamp binaries from the nearest tag when present (for example v0.1.0), else
# the short commit from git describe. Override with VERSION=... make build.
# An unstamped `go build` without these ldflags still reports "dev".
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo.Version=$(VERSION)

build:
	mkdir -p bin
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/factoryd ./cmd/factoryd
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/factory-worker ./cmd/factory-worker
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kfactory ./cmd/kfactory

tidy:
	go mod tidy

# The banking showcase. One command runs the six synthetic scenarios
# against a real PostgreSQL (AKF_TEST_ADMIN_DSN and AKF_TEST_APP_DSN, as for
# make test), the Temporal test environment and the in-memory fixture forge. It
# needs no credential and no network. With TEMPORAL_ADDRESS set it also re-runs
# scenarios A and E on that live server. It writes demo-report.json,
# demo-report.md and go-test.json to DEMO_OUT and exits nonzero on a failed or
# skipped scenario, test or required live run. DEMO_OUT is made absolute
# because go test runs from the package directory.
# See examples/banking/README.md and docs/runbooks/banking-showcase.md.
DEMO_OUT ?= demo-out
demo-v2:
	mkdir -p $(DEMO_OUT)
	rc=0; AKF_DEMO_OUT=$(abspath $(DEMO_OUT)) AKF_DEMO_COMMAND="make demo-v2" \
	  AKF_DEMO_COMMIT="$$(git rev-parse HEAD 2>/dev/null)$$(git diff --quiet HEAD -- 2>/dev/null || echo -dirty)" \
	  go test -race -count=1 -p 1 -json -run '^Test38ADemoV2SixScenarios$$' ./internal/demo > $(DEMO_OUT)/go-test.json || rc=$$?; \
	  go run ./internal/demo/cmd/democheck -dir $(DEMO_OUT) -test-exit $$rc $(if $(TEMPORAL_ADDRESS),-require-live,)

# The knowledge graph demo: publishes examples/banking/graph-knowledge into a
# test workspace and prints every labelled edge and context. Same database as
# demo-v2. It fails if an edge or a context is wrong.
demo-graph:
	go test -count=1 -v -run '^TestGraphCorrectnessEval$$' ./internal/retrieval

# Start only the factory Postgres 19 + pgvector service from Compose (roles
# are created by deployments/postgres-init on first boot). For newcomers who
# do not already have a local database.
demo-postgres:
	$(COMPOSE) up -d postgres
	@echo "waiting for postgres to accept connections"
	@for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do \
	  $(COMPOSE) exec -T postgres pg_isready -h 127.0.0.1 -U akf -d akf >/dev/null 2>&1 && exit 0; \
	  sleep 1; \
	done; \
	echo "postgres did not become ready; try: $(COMPOSE) logs postgres" >&2; exit 1

demo-down:
	$(COMPOSE) stop postgres

# One-command path from a fresh clone: Compose Postgres, then the showcase.
# Uses the Compose TCP DSNs so a host without a Unix-socket Postgres works.
demo: demo-postgres
	AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable' \
	AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable' \
	$(MAKE) demo-v2

# Create database akf (if needed) and the akf_app / akf_operator roles.
# Respects AKF_TEST_ADMIN_DSN, AKF_INSTALLER_DATABASE_URL, DATABASE_URL and PG*.
# Requires psql. Prefer `make demo` / `make demo-postgres` when using Compose.
db-init:
	./scripts/db-init.sh

# The chart carries a copy of the alert rules so a packaged chart does not
# depend on a symlink. Edit deployments/monitoring/prometheus-rules.yaml, then
# run make chart-rules. CI fails when the two differ.
CHART := deployments/helm/akf
chart-rules:
	cp deployments/monitoring/prometheus-rules.yaml $(CHART)/files/prometheus-rules.yaml

helm-check:
	cmp deployments/monitoring/prometheus-rules.yaml $(CHART)/files/prometheus-rules.yaml
	helm lint --strict $(CHART) -f $(CHART)/ci/minimal-values.yaml
	helm lint --strict $(CHART) -f $(CHART)/ci/full-values.yaml
	helm template akf $(CHART) -f $(CHART)/ci/minimal-values.yaml > /dev/null
	helm template akf $(CHART) -f $(CHART)/ci/full-values.yaml > /dev/null

dev-up:
	$(COMPOSE) up -d postgres temporal-postgres temporal temporal-ui factoryd factory-worker

dev-down:
	$(COMPOSE) down

# Render the documentation site (GitHub Pages) into site/out.
site:
	cd site && go test -count=1 ./... && go run . -root .. -out out

site-serve: site
	cd site/out && python3 -m http.server 8000
