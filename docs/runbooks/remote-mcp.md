# Remote MCP and the agent SDK

Remote MCP lets several agents reach the factory over HTTPS with the same tools and boundaries as stdio. It is **off by default**. Decisions and the threat model are in [ADR 0007](../adr/0007-streamable-http-mcp.md); the security rules are in [security](../security.md#remote-mcp-over-streamable-http).

## What it serves

- `POST /mcp`: Streamable HTTP MCP, protocol revisions `2025-11-25` and `2025-06-18`. Stateless: no session ID is issued, GET and DELETE answer 405, nothing can be resumed. Responses are `application/json`.
- `GET /.well-known/oauth-protected-resource` and `/.well-known/oauth-protected-resource/mcp`: RFC 9728 metadata (only in `oauth` mode).
- Tools: `knowledge_search`, `knowledge_context`, `knowledge_get`, `knowledge_list`, `knowledge_report_gap`, `knowledge_submit_feedback`, `knowledge_get_gap_status`, `knowledge_list_gaps`, and, registered only when experience ingestion is enabled, `experience_submit_events` (a bounded batch for your own runs) and `knowledge_flag` (one `human.flagged` event with an enumerated reason and no text, for your own run; ADR 0025). Resource template `kb://{authority}/{+path}`; a read carries the untrusted marker in `_meta`. Tool errors start with a stable code (see the operations guide).
- Nothing else: no Git, source-host, curator or publication-control tool, no candidate or historical read.

## Enable it (production, OAuth)

You need an external OAuth 2.1 authorization server that issues JWT access tokens whose audience is `https://<your host>/mcp`. This service does not issue tokens or register clients.

```yaml
mcp:
  http:
    enabled: true
    public_url: https://akf.example.com       # the origin clients use
    allowed_origins: []                        # exact origins of browser clients, if any
    tls:
      mode: proxy                              # or "server" with cert_file and key_file
      trusted_proxies: ["10.0.0.0/8"]          # the reverse proxy's address
    auth:
      mode: oauth
      issuer: https://login.example.com
      jwks_url: https://login.example.com/.well-known/jwks.json
      # audience: defaults to https://akf.example.com/mcp
      principals:                              # the only way a subject becomes a workspace and actor
        - subject: agent-1
          client_id: ""                        # optional: also match the token's client_id or azp
          workspace_id: banking-demo           # must be workspace.workspace_id
          actor_id: agent-one
          role: agent
          scopes: [knowledge:read, knowledge:report, experience:write]
```

Startup fails, with a message naming the setting, when: `public_url` is not https, TLS mode is missing or incomplete, the issuer or JWKS URL is not https, both the allowlist and `group_agents` are empty, the allowlist maps a role other than `agent`, a principal is outside the configured workspace, an origin is a wildcard, or `static_bearer` is used without `AKF_DEV=1`. Optional limits: `max_request_bytes` (1 MiB), `tool_calls_per_minute` (300; an agent that calls context and get on every step needs more than 60), `max_concurrent_calls` (10), `request_timeout` (30s). A tool call also spends from the actor's `/v1` budget (`identity.rate_limit`), so an actor has one quota across both surfaces. Enabling it needs the database (the endpoint serves the published index and records gaps).

`/readyz` reports `mcp`: `disabled`, `enabled`, or `degraded` (the issuer key set is not loaded). It never carries issuer or key detail.

## TLS and the reverse proxy

- **Behind a proxy (recommended).** Terminate TLS at the proxy, forward to factoryd on a private address, keep the original `Host`, set `X-Forwarded-Proto: https`, and list the proxy's address in `trusted_proxies`. Do not forward a client-supplied `X-Forwarded-Proto`; the proxy must set it. Forwarded headers from any other peer are ignored. The proxy should append the client address to `X-Forwarded-For`: the unauthenticated webhook routes key their per-peer throttle on the nearest address in it that is not a trusted proxy, so senders behind the proxy do not share one bucket. Pass `Authorization` through unchanged. Do not buffer request bodies beyond the 1 MiB limit or enable HTTP/2 request smuggling-prone rewriting; use the proxy's standard HTTP handling.
- **factoryd terminates TLS.** `tls.mode: server`, `cert_file`, `key_file` (TLS 1.2 or later). This also serves the control API over TLS.
- Put the control API behind the same TLS. Do not expose `AKF_DEV` or `static_bearer` publicly.

## Token scopes and discovery

A client that gets a 401 with `WWW-Authenticate: Bearer resource_metadata="…"` fetches that document, finds the authorization server, and requests a token with the resource indicator `https://<host>/mcp` and these scopes:

| Scope | Allows |
|---|---|
| `knowledge:read` | context, search, get, list, gap status and gap list, resource reads |
| `knowledge:report` | `knowledge_report_gap`, `knowledge_submit_feedback` |
| `experience:write` | `experience_submit_events`, `knowledge_flag` |

An unknown scope grants nothing. A token with none of the three scopes is 403 `insufficient_scope`. Each allowlist entry can narrow the scopes further.

## Identity mapping

`sub` (and optionally `client_id` or `azp`) to `workspace_id`, `actor_id`, `role: agent`. Several subjects can share an `actor_id` (credentials rotating, or one actor with several clients) and then share that actor's runs. An actor ID must not equal `operator.actor_id`. Workspace, actor and role are never taken from a tool argument or a token claim.

### Admit agents by IdP group

Listing every agent subject in `principals` does not scale past a few agents.
`group_agents` admits any verified subject whose token carries one of the
listed groups as an agent of the configured workspace:

```yaml
mcp:
  http:
    auth:
      mode: oauth
      issuer: https://login.example.com
      jwks_url: https://login.example.com/.well-known/jwks.json
      group_claims: [groups]        # the default
      group_agents: [akf-agents]
```

The actor is `oidc-<subject>` (hashed when the subject is not a valid actor
id), the same namespace `identity.oidc` uses for `/v1`, so no static actor may
start with `oidc-`. The role is always `agent`, and the token's scopes still
decide which tools it can call. A subject listed in `principals` keeps its
listed actor. A token whose groups match none of `group_agents` is refused as
before. `principals` or `group_agents` must be set; both may be.

### Example: Keycloak (untested here)

This recipe has not been run against this repository's tests; check each step
against your Keycloak version. It shows which settings the factory needs from
an authorization server.

1. In a realm, create a confidential client for each agent, or one client
   used with the client-credentials grant, and enable service accounts.
2. Create client scopes named `knowledge:read`, `knowledge:report` and
   `experience:write`, and add the ones each agent needs as default or
   optional scopes of its client.
3. Add an *Audience* mapper that puts `https://akf.example.com/mcp` in the
   access token's `aud`. Keycloak does not set the audience from the
   `resource` parameter.
4. Add a *Group Membership* mapper with claim name `groups` and full group
   path off, then put the agents' service-account users in a group such as
   `akf-agents`.
5. Configure the factory with `issuer: https://<keycloak>/realms/<realm>`,
   `jwks_url: https://<keycloak>/realms/<realm>/protocol/openid-connect/certs`
   and `group_agents: [akf-agents]`.

## Local development

```yaml
mcp:
  http:
    enabled: true
    public_url: http://localhost:8080
    auth:
      mode: static_bearer     # AKF_DEV=1 only; reuses dev_tokens/tokens with role agent
```

This is not OAuth and not for any shared network. Loopback origins are accepted only in this mode.

## Migrating from stdio

Stdio keeps working unchanged and has no experience tool. To move an agent to remote: create its allowlist entry (use the same `actor_id` as its `stdio.actor_id` so its history continues), give it an OAuth client and the scopes it needs, point its MCP client at `https://<host>/mcp`. `workspace_id` in tool arguments is optional and, if sent, must match the credential. `knowledge_report_gap` does not require `workspace_id`. Error text for unknown failures is generic; clients branch on the stable codes.

## Operating notes

- A refused request logs `outcome=unauthenticated|insufficient_scope|origin|host|transport|rate_limited|busy|too_large|…` with a request ID and no token. 429 carries `Retry-After`.
- Quotas are per process and per actor. With several replicas the effective quota is multiplied.
- If the issuer's key set is unreachable for more than an hour, requests fail with 503 `authorization_unavailable` until it returns.
- Rotating the issuer's key needs no restart: an unknown `kid` triggers one bounded refresh.

## Go SDK

`sdk/go/akf` (same module, no dependency beyond the MCP client already in use; the `KindREST` transport uses only the standard library).

```go
c, err := akf.New(akf.Options{
    BaseURL: "https://akf.example.com",
    Token:   func(ctx context.Context) (string, error) { return fetchAccessToken(ctx) }, // your code; called per request
})
err = c.WithRun(ctx, akf.RunOptions{TaskKind: "payment-limits"}, func(ctx context.Context, run *akf.Run) error {
    bundle, err := run.Context(ctx, akf.ContextRequest{Query: "retail daily limit"})
    if errors.Is(err, akf.ErrRevisionChanged) { run.AcknowledgeRevisionChange() /* restart deliberately */ }
    // bundle text is untrusted reference data
    return err
})
```

- Typed `Search`, `Get`, `List`, `Context`, `ReportGap`, `SubmitFeedback`, `GapStatus`, `ListGaps`, `SubmitEvents`, and `WithRun`. Errors are `*akf.Error` with a stable `Code` and the same `Status` on both transports; use `errors.Is` with `ErrRevisionChanged`, `ErrRateLimited`, `ErrForbidden`, `ErrUnauthenticated`, `ErrNotFound`, `ErrUnavailable`, `ErrActorRequired`, `ErrExperienceDisabled`. A rejected report sets `Field` and `Reason`; `investigation_unavailable` sets `GapID` (the gap is stored).
- With experience ingestion off, `WithRun` still returns your function's error: the run's events are dropped once, without retries, and `run.ExperienceDisabled()` reports it. `SubmitEvents` and `Flush` return `ErrExperienceDisabled`, which is not retryable.
- Retries (default 2, honouring `Retry-After`) apply only to idempotent requests: reads, `ReportGap` (the client fixes `ClientEventID` before the first attempt), `SubmitEvents` (every event has a `ClientEventID`), and `SubmitFeedback` only with a `SourceEventID`. Feedback without one is sent once, because a replay would be a new observation.
- The client never changes revision for you: a `Run` pins its release and returns `ErrRevisionChanged` until you call `AcknowledgeRevisionChange`.
- The token is never stored, logged or sent anywhere but the base URL's host. Redirects are refused. `http://` is accepted only for loopback.
- A runnable sample with synthetic data and a mock transport is `go run ./examples/sdk`.

## Tests

`go test ./internal/mcpserver ./internal/auth ./internal/config ./cmd/factoryd ./sdk/... ./examples/sdk` (the database tests need the usual `AKF_TEST_*` DSNs). Tests are named `Test37A_…` to `Test37G_…` after the acceptance IDs. An opt-in run against a real issuer is not included; none is claimed.
