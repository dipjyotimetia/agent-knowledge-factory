# Audit log: keys, verification and checkpoints

The audit log is a per-workspace hash chain in `audit_events`. The rules are in
[docs/security.md](../security.md#audit-log-integrity-and-read-attribution)
and [ADR 0012](../adr/0012-audit-integrity.md).

## Configure the HMAC key (optional, recommended)

```yaml
audit:
  hmac_key_ref: env:AKF_AUDIT_HMAC_KEY   # at least 32 bytes
  hmac_key_id: k1                        # default k1
  verify_key_refs:                       # retired keys, verification only
    k0: env:AKF_AUDIT_HMAC_KEY_K0
```

`AKF_AUDIT_HMAC_KEY_REF` and `AKF_AUDIT_HMAC_KEY_ID` override the file. Every
process that writes audit rows needs the same configuration: `factoryd`,
`factory-worker` and `kfactory`. A reference whose variable is unset or shorter
than 32 bytes stops the process at start.

Without a key the chain is unkeyed SHA-256 (still versioned). That is the
default and needs no action.

### Turning the key on

1. Set the key on every writer at once, then restart them.
2. Run `kfactory audit verify` and store a checkpoint.

Once a keyed row exists, a later unkeyed row breaks the chain. A writer that
lacks the key (an old pod, a forgotten CLI config) during the change makes
`verify` fail at that row. Do not remove the key afterwards.

### Rotating the key

Move the current key id and reference into `verify_key_refs`, set a new
`hmac_key_ref` with a new `hmac_key_id`, and restart every writer. Keep the old
key for as long as you need to verify rows or checkpoints signed with it.

## Verify

```sh
kfactory audit verify --config config.yaml --workspace <id>
kfactory audit verify --config config.yaml --workspace <id> --checkpoint checkpoints.jsonl
```

Output on success: `audit chain ok: N rows (L legacy, K keyed), head chain_seq S`.
`L` counts unhashed rows accepted up to the workspace's
`audit_chain_genesis.legacy_rows`. Nothing writes that table, so `L` is 0 and an
unhashed row fails verification.

| Error | Meaning |
|---|---|
| `audit hash chain is broken at chain_seq N: ...` | A row was changed, removed, renumbered or blanked, or an unkeyed row follows a keyed one. Treat as an incident. |
| `audit hash key is not configured "kN"` | A row or checkpoint names a key this process lacks. Add it under `verify_key_refs`. |
| `audit chain does not match the checkpoint` | Rows at or below the checkpoint were deleted or rewritten. Treat as an incident. |
| `audit checkpoint signature is invalid` | The checkpoint file was edited or signed with another key. |

Without `--checkpoint`, deletion of the newest rows cannot be detected.

## Checkpoints (external anchoring)

```sh
kfactory audit checkpoint --config config.yaml --workspace <id> >> checkpoints.jsonl
```

The command verifies the chain first and refuses to anchor a broken one. It
prints one JSON object:

```json
{"version":1,"workspace_id":"ws","chain_seq":42,"event_hash":"…","time":"2026-12-06T03:00:00Z","mac_alg":"hmac-sha256","key_id":"k1","mac":"…"}
```

Store every checkpoint in write-once storage (S3 Object Lock in compliance
mode, Azure immutable blob, GCS bucket lock) under an account the database
operators cannot administer. Take one on a schedule (for example hourly) and
before and after any maintenance with superuser access. `verify --checkpoint`
accepts a file of several concatenated checkpoints and checks each.

Without a key the checkpoint has `mac_alg: none` and `kfactory` warns; its
integrity then rests entirely on the write-once store.

## Workspace teardown

The runtime and operator roles cannot update or delete audit rows. A
superuser deletes a workspace's `audit_events` rows and then the workspace
(`audit_chain_genesis` cascades). Take a final checkpoint and export first if
the records must be retained.

## Read attribution

`query_logs` rows hold `operation`
(`search`, `get`, `context`), `actor`, `actor_role`, `client` (`http`, `mcp`)
and up to 64 returned item URIs. Example:

```sql
SELECT created_at, operation, actor, client, item_uris
FROM query_logs WHERE workspace_id = 'ws' AND actor = 'agent-7'
ORDER BY created_at DESC LIMIT 50;
```

Rows expire with workspace retention like the rest of `query_logs`.
