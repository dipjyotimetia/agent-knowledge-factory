---
type: Reference
title: Ledger consumer guide
description: How a team builds and runs a ledger consumer.
tags: [banking, events]
status: stable
x-akf-domain: events
x-akf-owner: events-team
x-akf-review-due: "2036-06-01"
generated: { by: "human:seed", at: "2026-10-01T00:00:00Z" }
verified: { by: "human:seed", at: "2026-10-02T00:00:00Z" }
---

# Contents of the contract

Read about [delivery](/events/movement-contract.md#delivery), [ordering](/events/movement-contract.md#ordering),
[retention](/events/movement-contract.md#retention) and [dropping repeats](/events/movement-contract.md#dropping-repeats).

# Catching up

A consumer that was offline catches up from its last offset. The backlog holds
repeats, so follow [dropping repeats](/events/movement-contract.md#dropping-repeats) first.
