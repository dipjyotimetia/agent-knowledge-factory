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
Each record is one state change of one movement, and a record can be delivered more than once.

# Consumers

External consumers must deduplicate by `movementId` before any side effect.
Drop a repeat of the same `movementId` and keep the first.

The procedure is [movement event dedupe](/skills/movement-event-dedupe/SKILL.md).
