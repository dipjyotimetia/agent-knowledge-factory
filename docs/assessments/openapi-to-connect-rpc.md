# Assessment: moving the control API from OpenAPI to Buf + Connect RPC

Status: assessment, no decision taken. Date: 2026-12-06.
Scope: `internal/api`, `schemas/openapi.yaml`, `sdk/go/akf`, and what depends on
them: MCP parity, telemetry, deployments and docs.

This came out of three independent read-only reviews: the API surface, the
consumers, and security/governance. The file:line references were correct when
this was written.

## 1. Summary

**Recommendation: go, with conditions. Do it incrementally, keep the REST wire
format compatible, and never as a big-bang swap.**

- The `.proto` files become the contract. Today a hand-written OpenAPI is
  checked only for which routes exist; protobuf would also pin field shapes, and
  `buf breaking` would replace `openapi_test.go` route-drift checking with real
  wire-compatibility checks.
- Existing `/v1` REST/JSON clients must keep working without changes:
  - curl and runbooks
  - `sdk/go/akf` `KindREST`
  - the Prometheus SLOs
  - GitHub and source webhooks

  The way to do this is to serve Connect and the legacy REST paths from one
  implementation. That means `google.api.http` annotations, connectrpc.com/vanguard
  for transcoding, and a compatibility error writer. Connect is added next to
  REST; it does not replace it.
- Being honest about the benefit: today's only typed consumer is the Go SDK, it
  covers 7 of 25 protected routes, and MCP is the default agent transport. The
  gains are contract rigour, generated clients in other languages, and gRPC for
  internal callers. They are real but moderate. Roughly a third of endpoints
  return dynamic rows (`map[string]any`, `json.RawMessage`) that would become
  `google.protobuf.Struct`, and that adds little type safety.
- If no non-Go client or gRPC caller is planned, a cheaper alternative gives
  most of the contract benefit: generate Go types from `openapi.yaml`, or add
  field-level drift tests. Section 8 covers this.

## 2. Inventory

29 HTTP routes. 4 are public (`server.go:142-145`), and 25 are protected, each
with a role policy (`routes.go:46-70`, `routes.go:83-107`).

| Group | Routes | Connect fit |
|---|---|---|
| Probes | `GET /healthz`, `GET /readyz` | Stay plain HTTP |
| Webhooks | `POST /v1/github/webhook`, `POST /v1/sources/{id}/events` | Stay plain HTTP: HMAC is computed over the raw body, and GitHub fixes the payload URL |
| Agent surface (SDK and MCP mirror) | search, knowledge, context, gaps create/get, feedback create, experience events | Good fit. Phase 1 |
| Curation and review | gaps list/approval, feedback list/get/classification/dismissal, learning-candidates, experience runs/stats, metrics/learning, executions | Good fit (unary, paged lists) |
| Dynamic rows | `GET /v1/review`, `/v1/proposals`, `/v1/evaluations`, execution `Summary` | Weak fit: needs `Struct` |
| Raw batch | `POST /v1/experience/events` | Weak fit: the server ingests opaque bytes (`experience/decode.go:178`). Use `bytes` or a client stream later |
| Outside `internal/api` | `/mcp`, `/.well-known/oauth-protected-resource*`, metrics listener | Out of scope |

Nothing streams today. The paged lists (feedback, experience runs) could become
server streams later, but they don't need to.

No `.proto` or `buf.*` files exist yet. `google.golang.org/protobuf` is a direct
dependency in name only (one test imports it); grpc is indirect, through
Temporal. `kfactory` never calls the HTTP API, so the CLI is unaffected.

## 3. Blocking incompatibilities and how to resolve them

| # | Issue | Evidence | Resolution |
|---|---|---|---|
| 1 | Error shape `{code,message,error,request_id}` with about 25 app codes, several sharing one status (503 has 8 codes) | `experience.go:17-25`, `server.go:282-311`, SDK `transport.go:91-121` | Put the app code in a `google.rpc.ErrorInfo.reason` detail. A Vanguard/REST error writer emits the legacy JSON body. Build Connect errors from fixed messages, never `connect.NewError(code, err)` with an internal `err` |
| 2 | `Retry-After`, `WWW-Authenticate`, `X-Request-ID` headers | `auth.go:180`, `experience.go:94-108`, `routes.go:183-208` | Set them as response headers in interceptors, and mirror Retry-After in a `RetryInfo` detail for gRPC |
| 3 | Success status codes carry meaning: 201 vs 200 duplicate feedback, 202 queued | `feedback.go:80`, `ops.go:102`, `gap_intake.go` | Add an explicit body field (`duplicate`, `queued`). Keep the REST statuses through the transcoder's response hook |
| 4 | JSON: snake_case, int64 as numbers, zero values always present, explicit `null` scalars | `openapi.yaml:905,928`, `learningmetrics/types.go:94-173` | Use protojson with `UseProtoNames` and `EmitUnpopulated` on the REST path. Use `optional` or wrappers for nullable fields. int64 as string is a **breaking** change for REST JSON: keep int32/double where the range allows, or accept and document the change |
| 5 | `untrusted_content` must be `true`; a proto3 zero value would invert it | `knowledge.go:44-81`, AGENTS.md gotchas | Set it server-side in one helper, with a parity test across HTTP, MCP and SDK |
| 6 | String enums with hyphens (`insufficient-data`) | `learningmetrics/types.go:31-33` | Keep them as `string` with a protovalidate `in` rule, not proto enums |
| 7 | Polymorphic responses: `/v1/feedback/{id}` returns Record or Ack by role; `/v1/search` has two shapes depending on `revision` | `feedback.go:139`, `knowledge.go:14` | Use `oneof`. Split search into `Search` and `SearchAtRevision` RPCs |
| 8 | Strict decoding (`DisallowUnknownFields`, no trailing data) is a security property against forged `actor_id`/`workspace_id` | `feedback.go:16-60`, `gap_intake.go:31` | Connect JSON rejects unknown fields by default, but **binary protobuf keeps them silently**. Never read identity from the request, and add a test per RPC |
| 9 | GET query URLs (`/v1/search?q=`) | runbooks, SDK | Vanguard `get: "/v1/search"` maps query params to fields. Connect GET (`?message=`) stays off unless needed |
| 10 | Per-route metric labels drive the SLO alerts | `telemetry/instruments.go:115-127`, `deployments/monitoring/prometheus-rules.yaml:17-59` | An interceptor maps procedure to the legacy `route` label and derives `code_class` from the Connect code, because gRPC errors are HTTP 200. Don't let otelconnect replace `akf_http_*` |

## 4. Security invariants to keep (ranked by risk)

1. **Deny by default.** `enforce` refuses any mux pattern with no policy
   (`routes.go:113-137`). Generated `Unimplemented*Handler` makes every proto
   method routable. To keep the guarantee:
   - re-key `routePolicies` by procedure
   - an interceptor refuses any procedure that has no entry
   - a test walks the service descriptors with protoreflect, plus every Vanguard
     path, and checks them against the table
2. **Publication control stays off the network.** Add a test or lint rule that
   rejects hold, rollback, resume, quarantine or clear RPCs in any served proto
   package (AGENTS.md; `docs/security.md:75`).
3. **Limits.** Connect `ReadMaxBytes` defaults to unlimited, and gzip
   decompression is on by default. Set `WithReadMaxBytes` per handler to match
   today's caps (16 KiB, 64 KiB, batch). Cap client deadlines from
   `Connect-Timeout-Ms` and `grpc-timeout`. Replace `http.TimeoutHandler`, which
   buffers responses and breaks trailers and streaming, with a deadline
   interceptor that returns `CodeDeadlineExceeded`.
4. **Auth, workspace and rate limits stay net/http middleware in front of the
   Connect and Vanguard handlers**, so every protocol passes through them. This
   matches today's order in `server.go:154-175`.
5. **No CORS and no gRPC-Web for browsers** unless an ADR adds an exact Origin
   allowlist, the way MCP does (ADR 0007 §3). Never use a wildcard `connectcors`.
6. **No gRPC reflection** for anonymous callers. Leave it off.
7. **Audit.** `audit.Reader{Client:"http"}` and the feedback
   `channel CHECK IN ('mcp','http',…)` (migration 015). Decide whether Connect
   and gRPC traffic count as `http`; recommended, because it avoids a migration.
8. **Logs** must keep omitting query strings. Connect GET would move bodies into
   `?message=`.
9. **h2c.** gRPC needs HTTP/2. Today HTTP/2 is available only when factoryd
   terminates TLS (`main.go:320-361`). Connect and gRPC-Web work over HTTP/1.1.
   Defer h2c, and decide it in the ADR.

## 5. Consumers affected

- **`sdk/go/akf`.** Keep its public API as it is: the hand-written types,
  `*Error{Code,Status,RetryAfter}`, the sentinels, `Backend`/`Op`/`KindREST`, and
  the strict DTO test at `client_test.go:108`. The SDK deliberately imports no
  server package (`types.go:9-10`), so generated stubs should go in a separate
  package (for example `gen/akf/v1`) and the SDK can adopt them later behind a
  new `KindConnect`. Swapping its types would break every user, including
  `examples/sdk/main.go`.
- **MCP** shares the service layer (`retrieval`, `gaps`, `experience`,
  `feedback`, `index`), not the handlers. Its tool schemas come from Go struct
  tags, so protobuf cannot drive them directly. Keep the MCP structs and add a
  mapping layer and a three-way parity test.
- **Docs and runbooks.** About 25 files reference `/v1` paths
  (`docs/operations-guide.md:642-700`, runbooks, `security.md`, ADR 0010 and
  ADR 0013). Because the REST paths are kept, only the "how to call" sections
  change.
- **Helm and compose.** No Ingress or mesh templates. Probes stay on
  `/healthz` and `/readyz`. If gRPC is enabled, add `appProtocol` to the
  Service port.
- **CI.** Changes needed:
  - Add a `make proto` target and `buf lint`.
  - Add `buf breaking --against '.git#branch=main'`, which runs locally with no
    network.
  - Add `buf generate && git diff --exit-code`.
  - Pin buf and use local `protoc-gen-go` / `protoc-gen-connect-go` through
    `go install @vX`, not remote BSR plugins.
  - Commit the generated code.
  - Exclude `gen/` from `revive`.
  - Expect churn in `.github/deadcode.allow`, and filter generated code from
    the diff.
  - gosec scans generated code. Explain any finding; never add a bare `#nosec`.

## 6. Target architecture

```
proto/akf/v1/*.proto        services + messages, google.api.http annotations
buf.yaml / buf.gen.yaml     lint, breaking (local git), local plugins
gen/akf/v1/                 *.pb.go + akfv1connect/ (committed)

factoryd :8080
  otelx → Observe → MCP mount
    ├─ /healthz, /readyz, webhooks         net/http (unchanged)
    └─ /v1/*, /akf.v1.*/                    auth → workspace → ratelimit → audit ctx
         └─ vanguard.Transcoder
              ├─ Connect / gRPC / gRPC-Web  (protocols as enabled by ADR)
              └─ REST (/v1 paths, legacy JSON + error writer)
                   └─ connect handlers → interceptors (policy-by-procedure,
                      deadline, route-label metrics, error sanitiser)
                        └─ existing services (retrieval, gaps, feedback, …)
```

The OpenAPI document for the RPC routes is generated from the protos with
`protoc-gen-connect-openapi`, then merged with a small hand-written fragment
for the webhooks and probes. This keeps `schemas/openapi.yaml` published and
lets `openapi_test.go` keep checking route coverage.

## 7. Phased plan

Each phase is its own pull request and must pass `make check`.

| Phase | Content | Exit criteria |
|---|---|---|
| 0. Decide | Write **ADR 0022 "Control API on Connect RPC"**, amending ADR 0013 (§4 policy by procedure, §5 limits for every protocol), ADR 0012 §6 (transport value) and ADR 0003 (wire protocols). It settles: which protocols, h2c or TLS, CORS, reflection, limits and deadline cap, error compatibility, the int64 JSON policy, metric continuity, and the buf breaking policy | ADR merged |
| 1. Toolchain | `proto/`, `buf.yaml`, `buf.gen.yaml`, pinned tools, `make proto`, CI steps (lint, breaking, freshness), lint and deadcode exclusions. No served code | CI green with an empty `akf.v1` package |
| 2. Cross-cutting | Procedure policy table + deny-by-default interceptor + descriptor walk test; publication-control ban test; deadline and ReadMaxBytes; error sanitiser and legacy error writer (ErrorInfo/RetryInfo); route-label metrics interceptor | Tests prove every procedure has a policy and every error matches `openapi.yaml#/Error` |
| 3. Agent surface | `KnowledgeService` (Search, SearchAtRevision, Get, Context), `GapService` (Create, Get), `FeedbackService.Create`, `ExperienceService.Ingest`. Serve them through Vanguard on the **same** `/v1` paths and retire the old handlers for those routes | `sdk/go/akf` rig tests and the strict-DTO test pass unchanged; `openapi_test` passes; SLO metric labels unchanged; parity test across HTTP, MCP and SDK |
| 4. Curation and review | gaps list/approval, feedback admin, learning candidates, experience runs/stats, metrics, executions, review/proposals/evaluations (`Struct`) | All 25 protected routes on Connect; `routes.go` mux table removed |
| 5. Clients | Optional `KindConnect` in the SDK; publish the generated OpenAPI; update docs and runbooks; Helm `appProtocol` if gRPC is on | Docs updated |
| 6. Optional | gRPC over h2c, server streaming for paged lists, a BSR module for external SDKs | Only if an ADR amendment calls for it |

Rough size: phases 0–2 take about 1–1.5 weeks; phase 3 about 1 week; phase 4
about 1–1.5 weeks; phase 5 takes a few days. Most of the risk is in phase 2.

## 8. Alternatives considered

| Option | Pros | Cons |
|---|---|---|
| A. Status quo plus field-level drift tests (compare Go structs with the `openapi.yaml` schemas) | Cheapest; no wire change | No gRPC; no generated clients in other languages |
| B. OpenAPI-first codegen (oapi-codegen, strict server) | Contract-driven; keeps REST exactly | Weaker breaking-change tooling; the generated server fights the existing middleware |
| **C. Connect + Vanguard, REST compatible (recommended if multi-language or gRPC clients are expected)** | Proto contract, `buf breaking`, Connect, gRPC and REST from one implementation | New dependencies, transcoder and error-writer complexity |
| D. Connect only, drop REST | Simplest server | Breaks curl, runbooks, SDK REST, SLOs and the OIDC audience docs. Not acceptable |

## 9. Open questions for the owner

1. Is a non-Go client or an internal gRPC caller actually planned? This decides
   C over A/B.
2. Is int64 as a JSON string acceptable on the REST path, or must numbers stay
   numbers?
3. Should gRPC (HTTP/2) be enabled at all in phase 3, or only Connect plus
   REST over HTTP/1.1?
4. Should Connect and gRPC traffic be audited as `http`, or get a new
   `channel`/`Client` value (which needs a migration)?
