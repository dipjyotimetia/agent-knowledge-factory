---
name: payment-retry
description: Retry a failed payment safely. Use when a payment call timed out or returned an unavailable error.
license: Apache-2.0
metadata:
  author: banking-demo
  version: "0.1.0"
---

# Procedure

1. Keep the original `idempotencyKey`. Never generate a new one for a retry.
2. Wait with exponential backoff, starting at one second.
3. Stop after five attempts and report the payment as unknown.
