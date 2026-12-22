---
type: Reference
title: Replay notes
description: What the warehouse team wrote down about replays.
tags: [banking, events]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2036-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Warehouse replays

The warehouse loader must deduplicate by `movementId` when it replays a day.
