# Emergency rollback and recovery

Use this when a published release is wrong, unsafe or built on revoked material.
Publication control is a local operator action. It changes PostgreSQL state and
never writes to Git. Read the trust model in [security](../security.md) first.

## Before you start

- Work from an operator workstation with `operator.actor_id` (or `AKF_OPERATOR_ID`)
  and `AKF_OPERATOR_DATABASE_URL` set to the `akf_operator` role. Do not use the
  runtime or installer DSN. A runtime-role connection is refused.
- Every command prints a content-free summary and records an audit event and an
  immutable control event. Reasons are stable codes (`incident`, `bad-release`,
  `regression-confirmed`, `source-revoked`, `policy-change`, `security-review`,
  `maintenance`, `remediation-reviewed`, `false-positive`, `other`). Put detail
  in a short `--note`. Never put a secret in it.
- Mutating commands need `--yes` and, except `hold`, `--expected-generation`.
  If the generation changed, run `status` again.

```bash
kfactory publication status --config <config>
```

Note `generation`, `mode`, `active_sha`, `last_safe_release`, `head_sha`,
`quarantine` lines and `pending_operations`.

## 1. Stop the bleeding: hold

```bash
kfactory publication hold --reason incident --yes --config <config>
```

A hold stops every promotion: webhook pushes, reconciliation, `kfactory index`
and resumed operations. The worker keeps validating privately. Search keeps
serving the active release. A hold is safe to repeat.

## 2. Serve a known good release: rollback

```bash
kfactory publication rollback --sha <good-sha> --reason bad-release \
  --expected-generation <n> --yes --config <config>
```

Add `--quarantine-previous` to quarantine the release you are leaving.

Rollback holds first, then revalidates the target against the current policy
before it serves it. The target must be a release this workspace installed
earlier with a passing receipt and no open quarantine. Its tree is read from the
exact Git SHA, must match the install-time digest, and must still pass the
structure, secret, source-authority and critical retrieval checks. A source that
has been revoked since install rejects the target.

If rollback is refused, the pointer is unchanged and the workspace stays held.
The refusal code tells you why: `unknown-release`, `quarantined`, `invalid-receipt`,
`tree-mismatch`, `unverifiable` (forge unreachable, retry), `already-active`, or
`revalidation-<gate>`. Choose an older release and run `status` first.

After a successful rollback the workspace stays held at the new generation.
Pushes to the default branch, reconciliation and a worker restart cannot move
it. Both indexes are kept, and the superseded one is not readable.

## 3. Compromised or revoked content: quarantine

```bash
kfactory publication quarantine --sha <bad-sha> --reason incident \
  --expected-generation <n> --yes --config <config>
```

The quarantine is permanent until cleared. Any later tree that still contains
the invalid content is rejected with `quarantined-change`. A tree that removed
the content is evaluated normally. If the command output shows
`active-applicability unknown`, the forge was unreachable: the workspace is held
and the pointer is kept. Retry `status` and, if the active release carries the
content, roll back.

If the quarantine covers the active release the command moves to a revalidated
safe release in one transaction. If there is none it disables retrieval:
`retrieval unavailable`, and `GET /v1/search` and `GET /v1/knowledge` return
HTTP 503 with code `retrieval_unavailable`. This is intended. Do not re-enable
retrieval by editing the database.

A quarantine whose changed files could not be identified shows `resolved=false`
in `status`. Every descendant of that commit stays denied until you clear it.

## 4. Remove the change for good: a Git revert

The control plane never writes to Git, and the curator has no merge tool. Open
and merge a revert (or a corrected change) in the knowledge repository through
the normal human review process. The merged head then flows through the same
gate as any other change.

Execution proof (KF-35) behaves like retrieval proof here: a gap verified by
`proof_kind=execution` keeps its state, and its effect on a release that is no
longer served turns `inactive` (or `invalidated` after a confirmed regression),
so it is not reported as current proof. Resume and rollback revalidation run the same
release gate, including the execution replay when it is enabled.

## 5. Recover: resume

```bash
kfactory publication resume --reason remediation-reviewed \
  --expected-generation <n> --yes --config <config>
```

Resume validates the current default-branch head under the full release gate:
quarantine and remediation, current source authority, claim evidence, and
critical retrieval. If it fails, the command prints the outcome code and exits
non-zero, and the workspace stays held with a rejected control event recorded.

If it passes, the workspace returns to normal mode at a new generation and one
promotion is queued. The previous release keeps serving until the worker
promotes. If the head turns bad before the worker runs, the worker rejects the
operation and puts the workspace back into a hold in the same transaction. Check
`status` for `hold_actor publication-worker` and `hold_reason resume-validation-failed`.

Resume does not clear any quarantine. A head that is, or still contains,
quarantined content is rejected.

## 6. Clearing a quarantine

```bash
kfactory publication clear-quarantine --sha <sha> --reason false-positive \
  --expected-generation <n> --yes --config <config>
```

The quarantined commit is revalidated under the full gate with that quarantine
suspended. Only a passing validation clears it. Clearing never publishes and never
resumes.

## Recovery from partial failure

| Situation | What holds | Action |
|---|---|---|
| Rollback refused | Hold taken, pointer unchanged | Fix the cause or pick another target, then roll back again with the new generation |
| Database unreachable | Nothing changed | Retry. Reads keep using the active pointer |
| Forge unreachable during rollback | Hold in force, pointer unchanged | Retry rollback when the forge is back |
| Forge unreachable during quarantine | Quarantine recorded, hold in force | Check `active-applicability`, roll back if needed |
| Worker restarted | State is in PostgreSQL, not in memory | Nothing to do |
| Same command sent twice | First result is replayed | Nothing to do |
| `retrieval unavailable` | No safe release | Roll back to a validated release or resume under a validated head |

## Retention of the last safe release

Do not run manual cleanup on `knowledge_items`, `knowledge_releases` or
`publication_receipts`. Rollback needs the release record and its Git SHA.
Candidate indexes expire by design. Rollback rebuilds the index from the exact Git
SHA when needed, so keep the Git history. Never force-push or rewrite the
knowledge repository outside the erasure procedure in [erasure](erasure.md).

Retention prunes the staged index rows of old superseded releases (see
[retention](retention.md#release-pruning)). It always keeps the active release,
the last safe release, the newest `retention.keep_releases` installed releases
(default 5), releases named by an open quarantine, the base release of an
in-flight investigation and recent replay baselines. It prunes nothing while the
workspace is held, so an incident keeps every target. A rollback to a pruned
release is refused with `rollback target refused (pruned)` and the pointer does
not move: choose a retained release from `kfactory publication status`, or merge
a revert commit and let it pass the normal release gate. The release record,
its receipt and its control events are never deleted.

## Verify afterwards

```bash
kfactory audit verify --workspace <id> --config <config>
kfactory publication status --config <config>
```

The audit chain must verify. The control events are in `publication_control_events`
(read-only for every role, immutable).

## Upgrading to KF-25 and backing out

Migration 011 is additive. It adds control columns to `workspaces`, three new
tables, the `akf_is_operator()` function and three triggers. It holds every
existing workspace and records one `migration` control event per workspace.

1. Take a protected database backup and record each workspace's active release.
2. Create the `akf_operator` role (see the operations guide) before the first
   start, or let migration 011 create it without a login.
3. Start `factoryd` with the installer URL. It applies the migration and
   regrants `akf_app` and `akf_operator`. Verify `011_publication_control.sql`
   in `schema_migrations`, `mode held` in `kfactory publication status`, and
   that a pointer without a verified release reports `legacy_unverified true`.
4. Use the bootstrap procedure in the [publication runbook](publication.md) to
   resume each workspace explicitly. Do not infer approval from legacy rows.

To back out, stop the new services, redeploy the previous release and keep the
database as it is. Older binaries ignore the new columns and tables, and the
workspaces stay held, so they do not promote. Do not drop
`publication_control_events`, `release_quarantines` or `gap_release_effects`:
they are audit evidence. If you must remove the schema, export those tables first,
then drop the triggers, functions, tables and columns introduced by
`migrations/011_publication_control.sql` in reverse order and delete the
`schema_migrations` row.

A rollback target that carries an operator-withdrawn item (`kfactory knowledge withdraw`, KF-33) is refused with the code `withdrawn`. See [Knowledge lifecycle](knowledge-lifecycle.md).
