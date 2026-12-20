---
type: Reference
title: Branch deposit desk
description: How the branch deposit desk books a cash deposit to the ledger.
tags: [banking, desks]
status: stable
x-akf-domain: events
x-akf-owner: operations-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Booking

The branch deposit desk books each cash deposit to the ledger as one movement, after the teller counts the cash.

The field layout of a booked movement is in [movement event fields](/events/movement-fields.md).
