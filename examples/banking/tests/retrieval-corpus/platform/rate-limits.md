---
type: Reference
title: API rate limits
description: Request rate limits for the banking HTTP APIs and how clients should back off.
tags: [platform, api]
status: stable
x-akf-domain: platform
x-akf-owner: platform-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Limits

Each access token may make 100 requests per minute. Above that the API answers HTTP 429.

# Backoff

A 429 response carries a `Retry-After` header. Wait that many seconds before the next request. See [tracing headers](/platform/observability.md).
