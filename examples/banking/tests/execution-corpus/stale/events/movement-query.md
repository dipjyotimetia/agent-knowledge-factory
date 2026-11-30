---
type: DataAccess
title: Where to query movement events
description: How to read movement lifecycle events from the source of record. This page does not store event rows.
tags: [banking, events, query]
status: stable
x-akf-domain: events
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
sources:
  - id: movement-avsc
    resource: https://github.com/example/contracts/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/contracts/avro/movement-lifecycle-event.avsc
    title: movement-lifecycle-event.avsc
    author: "team:banking"
data_access:
  schema_version: 1
  id: movement-lifecycle-events
  domain: events
  owner: events-team
  provider: kafka
  source_ref: {connection_id: contracts, resource_id: movement-lifecycle-v1}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: movement-events-read-policy
    required_permissions: [topic-read]
    parameter_schema:
      type: object
      properties:
        movement_id: {type: string, maxLength: 64}
      required: [movement_id]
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
    - Read the contract for the field list. It is not repeated here.
---

# Query

Do not copy rows into this page. Query the pinned source for current movement events.
Filter on `movementId` when you need one record.
