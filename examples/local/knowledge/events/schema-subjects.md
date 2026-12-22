---
type: Reference
title: Schema Registry subjects
description: Confluent Schema Registry subject names for banking Avro events.
tags: [banking, avro, schema-registry]
status: stable
x-akf-owner: my-team
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
sources:
  - id: avro-readme
    resource: https://github.com/dipjyotimetia/distributed-systems/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/contracts/avro/README.md
    title: Avro event schemas README
    author: "team:banking"
---

# Subjects

Confluent Schema Registry subjects follow `{topic}-value`.

`movement-lifecycle-v1` therefore uses subject `movement-lifecycle-v1-value`.
`transaction-events` uses `transaction-events-value`.
`payment-events.v1` uses `payment-events.v1-value`.
