---
type: Reference
title: Payment refunds
description: How a refund of a settled payment is requested.
tags: [banking, payments]
status: stable
x-akf-domain: payments
x-akf-owner: payments-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Refunds

A refund of a settled payment is requested with `PaymentService.RefundPayment`. The refund is capped at the original amount.
