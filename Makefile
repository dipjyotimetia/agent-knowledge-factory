PATH := /usr/local/go/bin:$(PATH)
export PATH

.PHONY: test lint vet check dev-up dev-down db-init build tidy demo-v2 chart-rules helm-check site site-serve

test: vet
	go test -race -count=1 -p 1 ./...

vet:
	go vet ./...

lint:
	golangci-lint run ./...

check: lint test

VERSION ?= dev
LDFLAGS := -X github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo.Version=$(VERSION)

build:
	mkdir -p bin
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/factoryd ./cmd/factoryd
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/factory-worker ./cmd/factory-worker
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/kfactory ./cmd/kfactory

tidy:
	go mod tidy

# The banking showcase (KF-38). One command runs the six synthetic scenarios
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

db-init:
	psql -d akf -v ON_ERROR_STOP=1 -c "DO \$$\$$ BEGIN CREATE ROLE akf_app LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS; EXCEPTION WHEN duplicate_object THEN NULL; END \$$\$$;"
	psql -d akf -v ON_ERROR_STOP=1 -c "GRANT CONNECT ON DATABASE akf TO akf_app"
	psql -d akf -v ON_ERROR_STOP=1 -c "GRANT USAGE ON SCHEMA public TO akf_app"
	psql -d akf -v ON_ERROR_STOP=1 -c "DO \$$\$$ BEGIN CREATE ROLE akf_operator LOGIN PASSWORD 'akf' NOSUPERUSER NOBYPASSRLS; EXCEPTION WHEN duplicate_object THEN NULL; END \$$\$$;"
	psql -d akf -v ON_ERROR_STOP=1 -c "GRANT CONNECT ON DATABASE akf TO akf_operator"
	psql -d akf -v ON_ERROR_STOP=1 -c "GRANT USAGE ON SCHEMA public TO akf_operator"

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
	docker compose -f deployments/compose.yaml up -d postgres temporal-postgres temporal temporal-ui factoryd factory-worker

dev-down:
	docker compose -f deployments/compose.yaml down

# Render the documentation site (GitHub Pages) into site/out.
site:
	cd site && go test -count=1 ./... && go run . -root .. -out out

site-serve: site
	cd site/out && python3 -m http.server 8000
