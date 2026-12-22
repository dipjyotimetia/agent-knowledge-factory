---
type: Reference
title: Payout steps
description: What the merchant payout run does, step by step.
tags: [banking, payments]
status: stable
x-akf-domain: payments
x-akf-owner: payments-team
x-akf-review-due: "2036-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Order of the run

The merchant payout run locks the batch, sums it and sends it to the bank.

# Reports

Finance receives a summary by email.

# Manual release

Two people unlock the batch and send it again under the same batch number.
