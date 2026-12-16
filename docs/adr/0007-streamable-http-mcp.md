# ADR 0007: Remote MCP over Streamable HTTP and the agent SDK

**Status:** Accepted  
**Date:** 2026-11-30  
**Extends:** [ADR 0003](0003-security-boundary.md)

## Context

Agents so far reached the factory through stdio MCP, which is a trusted local process bound to one workspace and actor by configuration, or through the bearer-token control API. Remote MCP adds a network-facing MCP endpoint for several agents and a small Go client. The trust boundary must not move: the endpoint serves the active approved release, accepts gap, feedback and run-event writes, and offers no curator, Git, source-host or publication capability.

## Decision

1. **Library and version.** The existing `github.com/modelcontextprotocol/go-sdk` v1.9.0 provides the Streamable HTTP server (`mcp.NewStreamableHTTPHandler`) and client (`mcp.StreamableClientTransport`). No dependency is added. `github.com/golang-jwt/jwt/v5` was already a direct dependency (GitHub App tokens) and now also verifies access tokens; the SDK's own `auth` package is used to carry per-request identity. The SDK also knows revision `2026-07-28`. That revision is **not enabled**: the endpoint pins `ServerOptions.SupportedProtocolVersions` to **`2025-11-25` (preferred) and `2025-06-18`**, the revisions whose behaviour (JSON-RPC over POST, origin and host guidance, the OAuth 2.1 resource-server profile with RFC 9728 metadata and RFC 8707 audience) was reviewed. A client asking for anything else is answered with a pinned version or refused (`MCP-Protocol-Version` below the pin gets 400). Moving the pin is a deliberate change with its own review. Stdio keeps the SDK default and is unchanged.
2. **Stateless.** The handler runs with `Stateless: true` and `JSONResponse: true`. Each POST is one request/response with its own credential. No session ID is issued, so none can be guessed, shared between principals, or left to expire, and a request carrying `Mcp-Session-Id` is answered 404 before the SDK sees it. GET (event stream) and DELETE answer 405: there is no server-initiated message, no subscription and no stream to resume, so resumability is **not offered and not promised**. The SDK supports every capability the server needs (initialize and capability negotiation, tools, resource templates, JSON-RPC errors) in this mode. A stateful mode would need session-to-principal binding, a session cap and an expiry; it is a later option, not a default.
3. **Authentication before the SDK.** Every request, whatever the method, passes: Host allowlist, Origin allowlist (an absent Origin is a non-browser client; a present one must be allowlisted; no wildcard; no CORS headers are ever sent), transport security (TLS terminated by factoryd, or by a reverse proxy whose address is in `trusted_proxies` and which says `X-Forwarded-Proto: https`; a forwarded header from any other peer is ignored), bearer verification, then method, content-type, size, quota and concurrency checks. Only then is the SDK handler called, with a `TokenInfo` the HTTP layer built. Tool handlers read the workspace, actor, role and scopes only from that `TokenInfo` (`handlers.who`). A tool argument can only be compared against them.
4. **Identity.** Production mode `oauth` makes this service an OAuth 2.1 **resource server**: it validates JWT access tokens (algorithms RS256, ES256, EdDSA only; `none` and HS* are refused) against the issuer's JWKS for the configured issuer, the audience (default: the resource identifier `<public_url>/mcp`), expiry (with a small bounded skew), `iat`/`nbf`, and then maps the verified `sub` (and optional `client_id` or `azp`) to a workspace, `actor_id` and role through `mcp.http.auth.principals`, an explicit allowlist. A valid token for an unlisted subject is rejected. Only role `agent` can be mapped. Distinct clients for one actor share that actor's scope; rotation keeps the actor ID. This is the same `auth.Principal` contract as a static token. There is no identity provider, dynamic client registration or token exchange here, and a token is never forwarded to a source or provider. Scopes are `knowledge:read`, `knowledge:report` and `experience:write`; an unknown scope grants nothing, a principal entry can narrow scopes, and each tool checks its own scope. Protected resource metadata is served at `/.well-known/oauth-protected-resource[/mcp]` and in `WWW-Authenticate: Bearer resource_metadata=…`. Token introspection is not implemented.
5. **JWKS.** Only the configured key set URL is fetched, over https, with no redirect, a 5 s timeout and a 256 KiB bound. It is refreshed at most once a minute, on an unknown `kid` or after a 10 minute TTL; a cached key is used for at most one hour after a failed refresh, then the endpoint fails closed with 503. A key with an unknown `kid`, a different algorithm, an RSA modulus under 2048 bits or an invalid curve point is never used.
6. **Static bearer is development only.** `mode: static_bearer` accepts the existing control-API tokens (role `agent`), needs `AKF_DEV=1`, and is described everywhere as not OAuth-compliant. Without `AKF_DEV=1` the process refuses to start. Production configuration without TLS, an issuer, a JWKS URL, a principal allowlist or an https public URL also refuses to start with a message naming the setting. Nothing silently downgrades.
7. **Limits.** Body 1 MiB (ceiling 4 MiB); 60 tool calls/minute per actor (token bucket, ceiling 6000); 10 concurrent calls per actor (refused, not queued); 30 s request deadline. The HTTP request context is joined to the tool context, because the SDK does not tie a stateless handler's context to the request on these protocol revisions: a client disconnect or the deadline cancels the index query. A message is counted as a tool call unless it is a known cheap method, and a request body that is not exactly one JSON-RPC object (a batch, or a repeated `method` key) is not trusted to be counted as free.
8. **Same tools.** `NewRemote` and `New` register one tool list through one `build` function. The remote server adds `experience_submit_events` (a bounded batch for the caller's own runs through `experience.Service.IngestNative`); stdio does not, as experience ingestion decided. There is no revision, candidate, workspace or actor parameter that selects anything. `revision` on search and get is a value that must equal the active revision, as before.
9. **SDK.** `sdk/go/akf` (same module) defines its own wire types, so a downstream program does not import `internal`. The default transport is the remote MCP client with the same pinned protocol version; `KindREST` uses the control API with the standard library only; `Options.Backend` allows a mock. Retries cover only idempotent requests and transient failures. The token provider is called for every HTTP request and the token is sent to the base URL's host only, with redirects refused.

## Threat model (summary)

| Threat | Control |
|---|---|
| Unauthenticated or replayed use | Bearer on every method before the SDK; no session or query-string credential |
| Token for another resource | Audience must equal this resource; no passthrough |
| Stolen session ID | No sessions |
| DNS rebinding, cross-site browser calls | Host allowlist, Origin allowlist, no CORS |
| Cross-workspace or cross-actor access | Identity only from the verified token and allowlist; RLS as the app role; each tool rechecks scope |
| Candidate or historical reads | Only `retrieval.Public` and the published reader; `revision` must equal the active one |
| Quota exhaustion, slow bodies, huge bodies | Per-actor rate and concurrency, deadline, body bound, header bound |
| Issuer key set abuse (SSRF, oversize, flapping) | Fixed URL, no redirect, size and time bounds, refresh floor, fail closed |
| Secrets in errors and logs | Fixed error codes; no token, argument or body is logged |

## Consequences

- Production remote MCP can be enabled once an operator provides an issuer, an allowlist and TLS. It is off by default. The banking showcase's conformance run must use the OAuth mode.
- Statelessness costs one `initialize` per HTTP connection in clients that do not skip it, and means the server cannot push messages. Both are acceptable for tool/resource use.
- The SDK's `2026-07-28` support and its server-discovery handshake are unused. Adopting it is a future ADR.
- Rate limits are per process. Several factoryd replicas multiply the effective quota.

## Alternatives considered

- Stateful sessions bound to `TokenInfo.UserID` (the SDK supports it): more surface (cap, expiry, resume, GET streams) for no capability this server needs.
- Hand-written JWT verification: rejected in favour of the already-reviewed library with a restricted algorithm list.
- Token introspection: a network call per request; not needed for self-contained JWTs.

## Update (2026-12)

`knowledge_search` no longer takes `revision`: it always reads the active release. `revision` on `knowledge_get` still must equal the active revision. Error bodies are `{code, message, request_id}`; the earlier `error` field was removed.
