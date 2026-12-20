---
type: Reference
title: Ledger consumer catch-up
description: How the ledger team catches the ledger consumer up after it was offline.
tags: [banking, desks]
status: stable
x-akf-domain: events
x-akf-owner: operations-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Catch-up

When the ledger consumer was offline, it catches up on the backlog it missed before it serves new work. The ledger team owns the catch-up and checks that nothing was double booked.

The contract the consumer reads is [movement lifecycle events](/events/movement-lifecycle.md).
