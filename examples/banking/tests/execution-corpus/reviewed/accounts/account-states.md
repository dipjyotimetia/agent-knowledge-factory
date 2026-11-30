---
type: Reference
title: Account states
description: The lifecycle states of a customer account.
tags: [banking, accounts]
status: stable
x-akf-domain: accounts
x-akf-owner: accounts-team
x-akf-review-due: "2027-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# States

An account is ACTIVE, DORMANT or CLOSED.

# Dormancy

An account with no customer activity for 12 months becomes DORMANT. A DORMANT account rejects debits until it is reactivated.
