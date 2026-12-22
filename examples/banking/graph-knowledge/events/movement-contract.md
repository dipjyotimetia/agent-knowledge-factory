---
type: Reference
title: Movement contract
description: What a reader of the movement topic can rely on.
tags: [banking, events]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2036-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Delivery

A record arrives at least once.

# Ordering

Records of one account arrive in order.

# Retention

The topic keeps 30 days.

# Dropping [repeats](/events/replay-notes.md)

Readers must deduplicate by `eventId` before any side effect.
