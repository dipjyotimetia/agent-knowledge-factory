---
type: Reference
title: Movement lifecycle events
description: Contract notes for movement-lifecycle-v1, including how external consumers deduplicate.
tags: [banking, events, movement]
status: stable
x-akf-owner: my-team
sources:
  - id: avro-readme
    resource: https://github.com/dipjyotimetia/distributed-systems/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/contracts/avro/README.md
    title: Avro event schemas README
    author: "team:banking"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Contract

Topic `movement-lifecycle-v1` is produced by the transactions-service outbox.
There is no in-repo consumer. External consumers must deduplicate by `eventId`.

Field shapes are in [movement fields](movement-fields.md).
