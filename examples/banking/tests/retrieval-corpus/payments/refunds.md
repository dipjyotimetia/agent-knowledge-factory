---
type: Reference
title: Refunds
description: How long a payment can be refunded and the call that does it.
tags: [banking, payments, refunds]
status: stable
x-akf-domain: payments
x-akf-owner: payments-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Refund window

A settled payment can be refunded for 90 days. After that the customer must raise a dispute.

# Call

Use `RefundService.CreateRefund` with the original `paymentId`, which comes from [initiation](/payments/payment-initiation.md).
