---
type: Reference
title: Avro runtime and outbox
description: Wire format settings and outbox retention for banking producers.
tags: [banking, avro, outbox]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Runtime

Avro is the default wire format. Set `KAFKA_VALUE_FORMAT=json` to publish UTF-8 JSON instead.
The registry address is read from `SCHEMA_REGISTRY_URL`. See [subjects](/events/schema-subjects.md).

# Outbox

Published rows older than `TRANSACTIONS_OUTBOX_RETENTION_DAYS` are deleted. The default is 14 days.
