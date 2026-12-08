---
type: Reference
title: Dead-letter handling
description: Where undeliverable movement events go and how to replay them.
tags: [banking, events, operations]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Dead letters

A record that fails decoding three times is written to `movement-lifecycle-v1.dlq`.

# Replay

Fix the consumer, then replay the dead-letter topic into the main topic in order.
If the topic keeps growing, follow [escalation](/platform/oncall-runbook.md).

# Caveats

Do not replay records older than seven days. Consumers have already compensated for them.
