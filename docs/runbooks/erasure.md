# Erasure (data-subject and takedown requests)

`kfactory erasure` removes one target from operational state: a source object
(source id and location) or a free-text term. It is an operator capability: it
needs `operator.actor_id` and `AKF_OPERATOR_DATABASE_URL` (the `akf_operator`
role) and is refused while the workspace is under a [legal hold](retention.md#legal-hold).
It never writes to Git.

## What it does

One transaction:

| Target | Effect |
|---|---|
| source object | Revokes the object through the source revocation path (links revoked for every release, object recorded as revoked, generation advanced, snapshot bodies purged, gap provenance resting on them rejected). Deletes embeddings of sections of items that cite it and curator payloads of attempts that used its snapshots. |
| term | Empties snapshot bodies that contain it (purge receipt `erasure`), deletes query logs, traces and curator payloads that contain it, removes feedback text that contains it, clears the correction text and attributes of experience events that contain it (the event itself is kept; only the operator role may change it), reduces the run summaries of those runs again from the scrubbed events (start attributes become `unknown`, the check reference is removed and the outcome falls back to the agent-reported one), scrubs the same summary columns in place for a run whose events are already gone, deletes embeddings of sections that contain it, deletes knowledge claims whose entity or value contains it (a governance scan rebuilds claims from served knowledge). |

Matching is case-insensitive substring matching on the stored text (JSON text for
curator payloads and traces). Experience event attributes are matched on their
values only, not their names, so a term such as `model` or `version` does not
match every event. Identifier columns (`task_kind`, `tool_name`, `actor_id`, `run_id`) are
not matched by term erasure. A term must be at least 4 characters. An erasure that matches more than
10,000 rows of one table is refused and changes nothing: narrow the term.

It then records an `erasure_requests` row and an `erasure-applied` audit event.
The row holds the kind, a per-row salt, `sha256(salt || kind || 0x1f || value)`
(the term lower-cased; a source object as `source_id 0x1f location`), the reason
code, the actor, the row keys it touched (ids, run ids of scrubbed run summaries
and section digests) and counts. It
never holds the value. Ledger rows are immutable except `reapplied_at`, which only the operator role sets, and are never deleted.
The digest lets someone who already knows the value confirm it was erased; a
short or guessable value can be confirmed by brute force, so treat the ledger as
confidential.

Review records and derived rows that contain a term are counted in the report
and kept: proposals, gap reports, curator decisions, claim conflicts (entity),
learning candidates (entity, dismissal note), procedure candidates (steps,
entities) and feedback classification notes. They are the review history.
Decide on them separately.

### Search keeps serving quoted text until Git changes

Term erasure does not withdraw or change a knowledge item that quotes the term.
Search serves the approved Git content, so lexical search, context bundles and
`get` keep returning that text until a pull request that removes it is merged
and published (the report prints a `notice:` line when an item in the active
release still quotes the term). If the text must stop being served at once,
also withdraw the item (`kfactory knowledge withdraw`, see
[knowledge lifecycle](knowledge-lifecycle.md)).

The vectors of the quoting sections are deleted and are not recreated: the
erased section digests stay in the ledger (`targets.embeddings`) and the
re-embed pass never offers a digest the ledger names to an embedding provider
again, for either kind of erasure. Once the rewritten content is published its
new sections have new digests and are embedded normally.

## Run it

Always dry-run first. Prefer `--term-stdin` so the term stays out of shell
history.

```bash
printf '%s\n' 'Jane Q. Example' | kfactory erasure erase --config <config> --workspace <id> \
  --term-stdin --reason data-subject-request --dry-run
printf '%s\n' 'Jane Q. Example' | kfactory erasure erase --config <config> --workspace <id> \
  --term-stdin --reason data-subject-request --yes

kfactory erasure erase --config <config> --workspace <id> \
  --source-id docs --location people/jane.md --reason takedown
```

The output lists removed counts by table and every knowledge item in a retained
release that still quotes (term) or cites (source object) the target:

```
42 knowledge items still quote the target. Git is not changed by erasure:
  <sha> escalation.md okf://escalation (active)
```

## Remove it from Git

Erasure cannot change approved knowledge: Git is the source of truth.

1. Open a pull request that removes or rewrites the quoted content. It goes
   through the normal review and release gate. Once it is published, retention
   prunes the older releases that still hold the text (or set
   `retention.keep_releases` lower for a pass) and the embedding purge drops their
   vectors.
2. If the content must also leave Git history, rewriting history is a manual,
   out-of-band procedure. It is never done by the service:
   - Place a publication hold (`kfactory publication hold`).
   - Rewrite the knowledge repository with your Git host's approved tool (for
     example `git filter-repo`), force-push under your change process and ask
     the host to purge cached views and pull-request refs.
   - Every release whose commit was rewritten is no longer an ancestor of the
     default branch: rollback refuses it (`history-diverged`). Publish the new
     head through the normal gate, then resume.
   - Rewrite or delete forks, mirrors and local clones you control.

## After a backup restore

A restore from a backup taken before an erasure brings the erased rows back, and
the ledger rows are lost with them. Export the ledger after every erasure and
keep the file with the backups (it holds digests and row keys, not values):

```bash
kfactory erasure export --config <config> --workspace <id> --out erasure-ledger.jsonl
```

After a restore, before reopening traffic:

```bash
kfactory erasure apply --config <config> --workspace <id> --file erasure-ledger.jsonl --yes
```

`apply` inserts any missing ledger rows (same ids and digests), deletes or
scrubs the recorded row keys again (run summaries are reduced again after their
events are scrubbed; only summaries that changed are counted; every event of a
run the ledger names loses its correction text and attributes first, because a
backup older than the events' expiry restores events the erasure never saw) and, for a source object, finds the object
whose salted digest matches and revokes it again. It is idempotent and audited
(`erasure-reapplied`). It does not need the original value.
Then let retention run (it runs daily) before relying on the erasure: restored
events of runs the ledger never listed keep the term until retention deletes
them at their expiry.
