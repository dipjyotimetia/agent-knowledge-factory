---
type: Reference
title: Movement event fields
description: Avro fields carried on a movement lifecycle event.
tags: [banking, events, avro]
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
| `schemaVersion` | int | Starts at 1. |
| `eventId` | string | Identifier of this record. |
| `movementId` | string | The movement the record describes. |
| `money.currency` | string | ISO 4217 code. |
| `money.amount` | string | Decimal text, never a JSON number. |
| `occurredAt` | string | ISO-8601 instant ending in Z. |
