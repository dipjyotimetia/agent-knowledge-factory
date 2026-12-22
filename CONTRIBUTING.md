# Contributing

Thank you for helping. This file covers how to build, test and send a change. The rules that bind every change, for people and coding agents alike, are in [AGENTS.md](AGENTS.md); read its hard rules first, and [docs/architecture.md](docs/architecture.md) and [docs/security.md](docs/security.md) before changing behaviour.

## Set up

New to the project? Do [onboarding](docs/onboarding.md) first.

- Go 1.27.5 (CI's version), Make, golangci-lint v2.15.0, and PostgreSQL 17, 18 or 19 with pgvector for the tests (or Docker Compose via `make demo-postgres`). `psql` for `make db-init`. Helm 3 only for chart changes.
- [docs/codebase-map.md](docs/codebase-map.md) gives one line per package. Directories with local rules have their own `CLAUDE.md`; read the one for the directory you change.

## Build and test

| Command | What it does |
|---|---|
| `make build` | Builds `factoryd`, `factory-worker` and `kfactory` into `bin/`, stamped with `git describe` (override with `VERSION=…`) |
| `go test -count=1 ./internal/<pkg>/...` | Tests one package while you work |
| `scripts/check.sh` | The pre-pull-request checks, scoped to what changed since `origin/main`: gofmt, build, vet, golangci-lint, deadcode, every test that needs no database, the tests of changed packages that do, and `make site`. A minute or two; `CHECK_ALL=1` checks everything |
| `make test` | `go vet`, then the race-enabled suite with `-p 1` (the packages share one database) |
| `make lint` | golangci-lint |
| `make check` | Lint and the full race-enabled suite (about 12 minutes). CI runs it on every pull request; run it locally for a change that crosses packages |
| `make helm-check` | Lints and renders the chart with `ci/minimal-values.yaml` and `ci/full-values.yaml` |
| `make demo` | Compose Postgres 19 + pgvector, then the banking showcase |
| `make demo-v2` | The banking showcase against an already configured test database ([runbook](docs/runbooks/banking-showcase.md)) |
| `make site` | Tests the docs site generator and renders the site into `site/out`; it fails on a link to a missing file ([site/README.md](site/README.md)) |

Packages whose tests link `internal/testutil`, and `cmd/factoryd`, need PostgreSQL and fail without it. Shortest path: `make demo-postgres` (or `make demo`). Against a Postgres you already run, set it up once as in the [local development runbook](docs/runbooks/local-development.md#database-for-tests):

```bash
make db-init
export AKF_TEST_ADMIN_DSN="postgres:///akf?host=/var/run/postgresql&sslmode=disable"
export AKF_TEST_APP_DSN="postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable"
```

Live Temporal tests skip unless `TEMPORAL_ADDRESS` is set.

## Pull requests

- Branch from `main` and open a pull request. Nobody pushes to `main`.
- Run `scripts/check.sh` before you open it. Reviews follow [REVIEW.md](REVIEW.md): what counts as Important here, and how findings are reported.
- Keep a pull request to one concern, with a conventional commit title (`fix(publication): ...`, `docs: ...`).
- CI runs lint, vet, the full suite, `deadcode`, gosec, gitleaks, govulncheck, the chart render and the live Temporal and showcase jobs. If you add or remove an exported function that only tests or an eval reach, update `.github/deadcode.allow` in the same change. Do not add `#nosec` or a gitleaks allow entry without saying why in the pull request.
- Update the documentation that describes what you changed: the runbook, the [operations guide](docs/operations-guide.md) for variables and commands, [docs/README.md](docs/README.md) and [docs/codebase-map.md](docs/codebase-map.md) when you add a document or a directory, and the "Unreleased" section of [CHANGELOG.md](CHANGELOG.md) for anything an operator notices.
- A schema change is a new migration file and must be additive ([migrations/CLAUDE.md](migrations/CLAUDE.md), [upgrade runbook](docs/runbooks/upgrade.md)).
- Do not weaken a gate to make a test pass, and do not commit secrets, customer data or production payloads. Configuration stores references such as `env:NAME`.

Report a vulnerability privately as described in [SECURITY.md](SECURITY.md), not in an issue.

By contributing you agree that your contribution is licensed under the [Apache-2.0 license](LICENSE).
