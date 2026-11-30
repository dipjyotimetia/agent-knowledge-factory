---
name: movement-event-dedupe
description: Deduplicate movement lifecycle events before side effects. Use when writing consumers or integration tests for movement events.
license: Apache-2.0
metadata:
  author: banking-demo
  version: "0.1.0"
---

# Procedure

1. Read the movement lifecycle record.
2. Deduplicate by `eventId` before any side effect.
3. Drop a repeat of that key and keep the first record.
