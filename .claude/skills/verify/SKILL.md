---
name: verify
description: Run the factory the way an operator or an agent uses it, to show a change works and to see it refuse what it should refuse. Use after a change to the CLI, the MCP server, the HTTP API, retrieval, publication or the knowledge bundle, before opening a pull request.
---

# Verify a change by using it

Tests show the code does what its author expected. This shows the change
from the outside: build the binaries, give them a published workspace of
synthetic banking knowledge, and drive the surface you changed. Everything
here runs from a fresh clone, headless, with test data only: no GitHub App,
no model key, no network beyond Go modules.

For each change, report three things: the command you ran for the changed
behavior and what it printed, one input that should be refused and the
refusal it got, and anything that did not match what the docs say.
`scripts/check.sh` is separate and still runs; this does not replace it.

## 1. Build and a database

```bash
make build                      # bin/factoryd, bin/factory-worker, bin/kfactory
```

Use `AKF_TEST_ADMIN_DSN` if it is set. Otherwise `make demo-postgres` starts
PostgreSQL 19 with pgvector in Docker; then:

```bash
export AKF_TEST_ADMIN_DSN='postgres://akf:akf@127.0.0.1:5432/akf?sslmode=disable'
export AKF_TEST_APP_DSN='postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable'
```

Without Docker, see "Without Docker" in `docs/runbooks/local-development.md`.
Against a database you started yourself, run `make db-init` once for the
`akf_app` and `akf_operator` roles.

## 2. A published workspace

The banking learning cycle publishes a release of
`examples/banking/fixture-knowledge` through the real release gate, with an
in-memory forge, and leaves the workspace behind:

```bash
go test -count=1 ./internal/demo -run '^TestBankingLearningCycle$'
ws=$(psql "$AKF_TEST_ADMIN_DSN" -Atc \
  "select id from workspaces where id like 'banking-%' order by created_at desc limit 1")
mkdir -p /tmp/verify
sed "s/workspace_id: .*/workspace_id: $ws/" examples/banking/config.yaml > /tmp/verify/config.yaml
export AKF_DEV=1 AKF_MIGRATE_ON_START=0
export AKF_DATABASE_URL="${AKF_TEST_APP_DSN:-postgres://akf_app:akf@127.0.0.1:5432/akf?sslmode=disable}"
```

`AKF_DEV=1` loads the development tokens in that config and is for this
machine only.

## 3. Drive what you changed

**Knowledge bundle, validation, skills, data-access contracts** (no database):

```bash
./bin/kfactory validate examples/banking/fixture-knowledge   # ends "valid: 7 concepts, ..."
```

Then copy the folder to `/tmp`, break the thing you changed (remove a
required front-matter field, add a script to a skill) and check the error
names the file and the reason.

**MCP server** (`internal/mcpserver`, retrieval, `sdk/go/akf`): send JSON-RPC
lines on stdin. `knowledge_context` takes `query`; a gap needs `category`,
`summary`, `observed` and `expected`.

```bash
cat > /tmp/verify/rpc.jsonl <<'EOF'
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"verify","version":"0"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"knowledge_context","arguments":{"query":"How are duplicate movement events handled?"}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"knowledge_report_gap","arguments":{"category":"missing-knowledge"}}}
EOF
(cat /tmp/verify/rpc.jsonl; sleep 3) | timeout 20 ./bin/factoryd -mcp -config /tmp/verify/config.yaml 2>/dev/null \
  | jq -c '{id, tools: (.result.tools // [] | map(.name)), text: (.result.content[0].text // "" | .[0:300]), isError: .result.isError}'
```

Expect eight underscored tools, a context answer that opens with the
untrusted-content notice and cites `kb://banking/...`, and for id 4
`field=summary reason=required`.

**HTTP API** (`internal/api`, auth):

```bash
AKF_AGENT_TOKEN=verify-agent-token AKF_HTTP_ADDR=127.0.0.1:18080 \
  timeout 60 ./bin/factoryd -config /tmp/verify/config.yaml > /tmp/verify/http.log 2>&1 &
sleep 3
curl -s -w ' %{http_code}\n' 127.0.0.1:18080/readyz
curl -s -w ' %{http_code}\n' -H 'Authorization: Bearer verify-agent-token' \
  '127.0.0.1:18080/v1/search?q=duplicate+movement+events&limit=2'
curl -s -w ' %{http_code}\n' '127.0.0.1:18080/v1/search?q=x'   # 401 unauthenticated
```

Routes and their status codes are in `docs/operations-guide.md`.

**Operator CLI** (`cmd/kfactory`, publication control):

```bash
export AKF_OPERATOR_DATABASE_URL='postgres://akf_operator:akf@127.0.0.1:5432/akf?sslmode=disable'
./bin/kfactory publication status --workspace "$ws" --config /tmp/verify/config.yaml
./bin/kfactory publication resume --workspace "$ws" --reason other \
  --expected-generation 999 --yes --config /tmp/verify/config.yaml   # refused: generation changed
```

The workspace from step 2 is held (`mode held`) with an active release.

**The whole loop** (curator, workflows, publication, evaluation): `make demo-v2`
runs the six banking scenarios and writes `demo-out/demo-report.md`. Read the
report, not only the exit code. With `TEMPORAL_ADDRESS` set it also runs on a
live Temporal server.

**Chart and docs**: `make helm-check` (needs helm), `make site` and open the
changed page under `site/out`.

## 4. Clean up

Stop any `factoryd` you started. The test workspaces stay in the local
database and do no harm; `make demo-down` stops the Compose database.
