---
type: DataAccess
title: Where to query movement events
description: How to read movement-lifecycle events from the source of record. This page does not store event rows.
tags: [banking, events, query]
status: stable
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
sources:
  - id: movement-avsc
    resource: https://github.com/dipjyotimetia/distributed-systems/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/contracts/avro/movement-lifecycle-event.avsc
    title: movement-lifecycle-event.avsc
    author: "team:banking"
# data-access contracts: structured data-access contract. It describes how to read current
# movement events. It holds no rows, was not executed and grants no access:
# an agent runtime must hold its own topic-read permission. The review dates
# are far apart so the fixture does not expire during local demos.
data_access:
  schema_version: 1
  id: movement-lifecycle-events
  domain: banking
  owner: banking-platform
  provider: kafka
  source_ref: {connection_id: distributed-systems, resource_id: movement-lifecycle-v1}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: banking-events-read-policy
    required_permissions: [topic-read]
    parameter_schema:
      type: object
      properties:
        event_id: {type: string, maxLength: 64, description: Filters on the eventId field of the Avro contract.}
      required: [event_id]
      additionalProperties: false
  freshness: {strategy: query-at-runtime}
  validation:
    contract_ref: movement-lifecycle-event.avsc
    revision: 8e6680d683ac728f0f089bd60e4a96576ab4ed45
    checks: [schema-match, required-fields]
  scope: workspace
  classification: workspace-shareable
  sources: [movement-avsc]
  last_reviewed: 2026-11-24
  review_due: 2036-11-24
  limitations:
    - The field list lives in the Avro contract and is not repeated here.
---

# Query

Do not copy rows into this document. Query the pinned source.

Read `movement-lifecycle-v1` from the transactions-service outbox or the warehouse table that is loaded from that topic. Filter on `eventId` when you need one event. The field list lives in the Avro contract, not here.
