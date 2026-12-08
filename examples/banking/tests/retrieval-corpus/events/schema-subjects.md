---
type: Reference
title: Schema Registry subjects
description: Subject naming and compatibility for banking Avro topics.
tags: [banking, avro, schema-registry]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Subjects

Subjects follow `{topic}-value`. The movement topic therefore uses the subject `movement-lifecycle-v1-value`.

# Compatibility

Subjects are registered with BACKWARD compatibility. A new field needs a default.
See [the field list](/events/movement-fields.md).
