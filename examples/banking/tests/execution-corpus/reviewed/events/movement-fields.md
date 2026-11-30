---
type: Reference
title: Movement lifecycle fields
description: Avro fields carried on MovementLifecycleEvent for topic movement-lifecycle-v1.
tags: [banking, events]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Schema

| Field | Type | Notes |
| --- | --- | --- |
| `eventId` | string | Identifier of the event record. |
| `movementId` | string | The movement this event describes. |
| `type` | string | `DEPOSIT`, `WITHDRAWAL`, or `TRANSFER`. |
| `money.currency` | string | Currency code. |
| `money.amount` | string | Decimal text with two places, not a JSON number. |
| `status` | string | `PENDING`, `POSTED`, or `REJECTED`. |
| `occurredAt` | string | ISO-8601 instant ending in Z. |
