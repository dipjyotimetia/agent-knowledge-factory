---
type: Reference
title: Payment initiation API
description: The gRPC call that starts a payment and the key that makes it safe to retry.
tags: [banking, payments, grpc]
status: stable
x-akf-domain: payments
x-akf-owner: payments-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Call

Start a payment with `PaymentService.InitiatePayment`. The request carries `debtorAccountId`, `creditorAccountId`, `money` and `idempotencyKey`.

# Idempotency

Every request must set `idempotencyKey`. Reusing a key with a different body fails with `ALREADY_EXISTS`.
Reusing it with the same body returns the first result.
See [the retry procedure](/skills/payment-retry/SKILL.md) and [the cap](/payments/payment-limits.md).
