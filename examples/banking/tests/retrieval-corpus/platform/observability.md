---
type: Reference
title: Request tracing
description: How request identifiers and traces travel between banking services.
tags: [platform, observability]
status: stable
x-akf-domain: platform
x-akf-owner: platform-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Headers

Every service must forward the `X-Request-Id` header unchanged and log it with each line.

# Sampling

Traces are sampled at 10 percent. Errors are always kept.
