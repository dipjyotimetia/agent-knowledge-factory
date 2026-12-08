---
type: Reference
title: Daily payment limits
description: Per-customer daily payment limits by tier.
tags: [banking, payments, limits]
status: stable
x-akf-domain: payments
x-akf-owner: payments-team
x-akf-criticality: critical
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Limits

The daily payment limit is 10,000 AUD for the retail tier and 250,000 AUD for the business tier. See [customer tiers](/accounts/kyc-tiers.md).

# Caveats

A limit is checked at initiation. A payment above the limit is rejected with `LIMIT_EXCEEDED`, never queued.
