---
type: Reference
title: Loader handbook
description: What every loader of the event stream does.
tags: [banking, events]
status: stable
x-akf-domain: events
x-akf-owner: operations-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Schedules

A loader runs on the hour.

# Alerts

A loader that is late pages its owner.

# Storage

A loader writes to its own schema.

# Repeats

A loader must deduplicate by `eventId` before any side effect.
