---
type: Reference
title: Ledger consumer crash recovery
description: How the ledger team recovers records after the consumer crashed on bad records.
tags: [banking, desks]
status: stable
x-akf-domain: events
x-akf-owner: operations-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Recovery

When the ledger consumer crashed on bad records and has been fixed, the ledger team recovers the records it could not process.

Where those records go is described in [dead letters](/events/dead-letter.md).
