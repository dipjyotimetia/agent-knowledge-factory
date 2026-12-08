---
type: Reference
title: Movement lifecycle events
description: Contract notes for the movement lifecycle topic and how consumers deduplicate.
tags: [banking, events]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Contract

Topic `movement-lifecycle-v1` is produced by the transactions-service outbox.
Each record is one state change of one movement.
See [the field list](/events/movement-fields.md) and [dead letters](/events/dead-letter.md).

# Consumers

External consumers must deduplicate by `eventId` before any side effect.
Drop a repeat of the same `eventId` and keep the first.

The procedure is [movement event dedupe](/skills/movement-event-dedupe/SKILL.md).

# Caveats

Do not deduplicate by account and amount. Two real movements can share both.
