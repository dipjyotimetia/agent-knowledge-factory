# Control API identity

How callers of `/v1/*` are authenticated, authorized and limited. The design
is in [ADR 0013](../adr/0013-control-api-identity.md); the rules are in
`docs/security.md`, "Control API identity".

## Static tokens with an expiry

```yaml
tokens:
  - token_env: AKF_AGENT_TOKEN
    workspace_id: banking-demo
    role: agent
    actor_id: agent-one
    expires_at: 2027-03-31T00:00:00Z   # optional, RFC 3339
    not_before: 2026-12-01T00:00:00Z   # optional
```

A token outside its window gets 401. An agent token needs an `actor_id` to
report or read gaps and to submit experience (403 `actor_required`
otherwise); config load warns about one without it. Outside `AKF_DEV`,
factoryd refuses to start while a `token_env` is unset. To rotate: add the new token with its own
`token_env`, restart, move clients, then remove the old entry and restart.
Startup logs a warning for each token with no `expires_at` (not under
`AKF_DEV`) and for each token that has already expired.

## OIDC for `/v1`

```yaml
identity:
  oidc:
    enabled: true
    issuer: https://login.example.com/
    audience: https://akf.example.com/v1      # required, exact aud; must differ from the MCP audience of the same issuer
    jwks_url: https://login.example.com/.well-known/jwks.json
    algorithms: [RS256]                        # default RS256, ES256
    clock_skew: 30s
    group_claims: [groups]                     # default [groups]
    principals:                                # explicit subjects
      - subject: 00u1abcd
        workspace_id: banking-demo
        actor_id: rita
        role: reviewer
    group_roles:                               # admit by IdP group
      - group: akf-curators
        role: curator
    group_tags:                                # add authz tags by IdP group
      - group: finance-readers
        tags: [group:finance]
```

- A listed principal keeps its configured role; its groups only add tags.
- An unlisted subject needs a group that maps to exactly one role. It is bound
  to `workspace.workspace_id` and the actor `oidc-<subject>`.
- A group that is not mapped grants nothing. A claim value is never a tag.
- Static tokens keep working next to OIDC.

Check: `curl -H "Authorization: Bearer $JWT" https://akf.example.com/v1/workspace`.
A 401 with log line `oidc token rejected reason=<r>` names the cause
(`issuer`, `audience`, `expired`, `unmapped`, `ambiguous_group_role`,
`signature`, `unknown_key`). A 503 `auth_unavailable` means the JWKS could not
be loaded; requests fail closed until it loads.

The same `group_claims` and `group_tags` keys work under `mcp.http.auth` for
remote MCP principals. MCP has no group roles: MCP principals are agents.

## Rate limit

```yaml
identity:
  rate_limit:
    enabled: true            # default true
    requests_per_minute: 600 # per actor, ceiling 60000
    max_concurrent: 32       # per actor, ceiling 1000
```

The key is workspace plus actor id (or the role when a token has no actor).
Remote MCP tool calls spend from the same buckets, on top of the endpoint's own
`mcp.http.tool_calls_per_minute`, so one actor has one budget across both
surfaces. Past a bound the answer is 429 with `Retry-After`, code `rate_limited` or
`too_many_requests`. The Go SDK retries reads after `Retry-After`. Set
`enabled: false` to turn the limit off; startup then logs a warning.

## Adding a route

Add the route to `protectedRoutes` and its roles to `routePolicies` in
`internal/api/routes.go`. A route without a policy entry is refused for every
caller and fails `TestEveryProtectedRouteHasAPolicy`. Add its expected status
per role to `routeRoleStatus` in `routes_test.go`.
