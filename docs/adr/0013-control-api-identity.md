# ADR 0013: Control API identity, route policy and per-actor limits

**Status:** Accepted
**Date:** 2026-12-06

## Context

The HTTP control API (`/v1/*`) accepted only static bearer tokens loaded at
startup. They had no expiry, could be revoked only by a restart, and could not
come from an organization's identity provider. OAuth/JWT verification existed
only for remote MCP (ADR 0007), and it ignored IdP groups, so authz tags were
static per principal. Each handler checked roles inline, so a new route was
open to every role unless its author remembered the check. Remote MCP had a
per-actor quota; `/v1` had none.

## Decision

1. **OIDC for `/v1`, optional.** `identity.oidc` reuses the MCP verifier
   (`auth.OAuthVerifier`): exact issuer and audience, required expiry,
   asymmetric algorithms only, one JWKS URL. Static tokens stay; a static
   match is tried first, then OIDC. This service stays a resource server only.
2. **Explicit mapping only.** A verified subject becomes a principal through a
   `principals` entry or a `group_roles` entry. Groups that map to two roles
   reject the token. `group_tags` adds configured tags per group, for `/v1`
   and remote MCP. A raw claim value is never a role or a tag, and an unmapped
   group grants nothing. A group-admitted subject is bound to the process
   workspace and the reserved actor prefix `oidc-`.
3. **Static token windows.** `expires_at` and `not_before` (RFC 3339) are
   optional. Startup warns for a token without expiry outside `AKF_DEV`.
4. **One route policy table.** `internal/api/routes.go` maps every protected
   pattern to its roles. Routes are registered only from that file, each
   behind the policy. A missing entry is denied at runtime and fails a test.
   The policy writes the same refusal the inline check wrote, and a table test
   proves status and body match for every route and role.
5. **Per-actor limits on `/v1`.** The MCP token bucket and in-flight gate move
   to `internal/ratelimit` and are shared. `/v1` is limited by default (600 a
   minute, 32 in flight per actor); 429 carries `Retry-After`.

## Consequences

- Revocation for OIDC is token lifetime at the IdP; static tokens still need a
  restart, now bounded by `expires_at`.
- A deployment with one very busy actor may need to raise
  `identity.rate_limit` or turn it off.
- Inline role checks remain as defence in depth; changing a route's roles
  means changing both until they are removed.
