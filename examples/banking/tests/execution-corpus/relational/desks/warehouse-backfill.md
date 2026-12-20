---
type: Reference
title: Reporting warehouse backfill
description: How the data team backfills the reporting warehouse after a maintenance window.
tags: [banking, desks]
status: stable
x-akf-domain: events
x-akf-owner: operations-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Backfill

After a maintenance window the reporting warehouse loads the ledger records it missed, so each balance report counts every change once.

The records it loads follow [movement lifecycle events](/events/movement-lifecycle.md).
