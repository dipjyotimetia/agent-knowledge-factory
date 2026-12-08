---
type: Reference
title: Velocity rules
description: How many transfers a customer may make per minute before review.
tags: [banking, fraud]
status: stable
x-akf-domain: fraud
x-akf-owner: fraud-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Rule

The `velocity.max_txn_per_min` setting is 5. A sixth transfer inside one minute is held for manual review.

# Review

Held transfers are reviewed within 15 minutes by the fraud desk. Otherwise follow [escalation](/platform/oncall-runbook.md).
