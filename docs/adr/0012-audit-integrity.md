# ADR 0012: Keyed, versioned audit chain with external checkpoints

**Status:** Accepted  
**Date:** 2026-12-06

## Context

A review found that the audit chain did not hold up against anyone with
database write access:

- `Verify` skipped every row whose hash and previous hash were empty, so
  blanking every hash verified clean, and deleting the newest rows was never
  detectable.
- The hash was unkeyed SHA-256 and did not cover `chain_seq`, `created_at` or
  `request_id`.
- Nothing outside the database anchored the chain.
- The operator role was exempt from the immutability trigger.
- Knowledge reads were not attributed to an actor.

## Decision

1. **Versioned hashes.** `audit_events.hash_version` (1 for existing rows, 2
   for new) and `hash_key_id`. Version 2 hashes a length-prefixed encoding
   that adds the workspace, `chain_seq`, `request_id`, `created_at` and the
   key id. Version 1 rows verify under their original material, so no row is
   rewritten.
2. **Optional HMAC key.** `audit.hmac_key_ref` (`env:NAME`) makes version 2
   rows HMAC-SHA256. Off by default, because turning it on needs every writer
   to have the key at once (see the runbook). Retired keys verify through
   `audit.verify_key_refs`. After the first keyed row, an unkeyed row is a
   break (no downgrade).
3. **Legacy rows are counted, not inferred.** Migration 031 records in
   `audit_chain_genesis` how many pre-hashing rows each workspace had. Verify
   accepts at most that many unhashed rows and only before the first hashed
   row; hashed rows must run `chain_seq` 1..N. A missing genesis row means
   zero, so deleting it only makes verification stricter. The table is
   read-only for the runtime role and guarded by the same trigger.
4. **External checkpoints.** `kfactory audit checkpoint` prints a signed head
   for write-once storage; `kfactory audit verify --checkpoint` detects
   truncation or rewrite of rows at or below it. This is the only defence
   against a writer who deletes the tail or holds the key. Checkpoints stay an
   operator CLI action; nothing schedules or stores them in the service.
5. **No UPDATE for any role, DELETE only for a superuser.** No Go code updates
   or deletes audit rows. The workspace foreign key does not cascade, so
   teardown needs DELETE; a superuser keeps it. The operator role loses the
   030 exemption, and the "workspace already gone" branch is removed because
   with row-level security it depended on what the caller could see.
6. **Read attribution in `query_logs`.** Actor, role, transport and a bounded
   list of returned URIs, taken from the authenticated credential through the
   request context. No knowledge text.

## Consequences

- Upgrades are additive: existing chains verify unchanged.
- Enabling or removing the key is an operational step with a failure mode
  (mixed writers break the chain), documented in `docs/runbooks/audit.md`.
- A superuser can still disable triggers or rewrite everything; only the
  checkpoints, held outside their control, reveal that.
- Asymmetric signatures (so verifiers cannot forge) were not chosen: the
  write-once store is the anchor, and a shared HMAC key keeps the
  configuration to one `env:` reference. Revisit if third parties must verify
  checkpoints without holding the key.

## Update (2026-12)

The product had not been deployed, so migrations 001 to 038 were squashed into a baseline that creates the current schema on an empty database, now split by subsystem into `migrations/001_foundation.sql` to `migrations/008_row_level_security.sql`. Decision 3 no longer applies: there is no `audit_chain_genesis` table and no unhashed or version 1 row. Every audit row is hashed with version 2 and `Verify` fails an unhashed row. The "Upgrades are additive" consequence and the migration 030 exemption in decision 5 describe history only.
