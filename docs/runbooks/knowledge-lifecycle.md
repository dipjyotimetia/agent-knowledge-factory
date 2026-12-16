# Knowledge lifecycle, authority and conflict resolution (knowledge lifecycle)

This runbook covers the metadata an item can carry, how the server assigns authority, how conflicts are found and escalated, the stale and expiry policy, and the operator withdrawal. Read [security](../security.md#knowledge-lifecycle-authority-and-withdrawal-kf-33) first.

## Item metadata

All fields are optional OKF extensions under the `x-akf-` namespace, so an OKF v0.3 bundle that has none is unchanged. A field is the author's statement. None of them is authority.

| Field | Meaning |
|---|---|
| `x-akf-owner` | Who decides a conflict or a review. Else a `lifecycle.owners` path rule, else `lifecycle.default_owner`. |
| `x-akf-domain`, `x-akf-entity` | Domain and entity. A claim is only compared with claims of the same domain, entity and predicate. |
| `x-akf-scope` | `workspace` (default) or a narrower `team:`, `project:`, `service:` or `user:` scope. A narrower scope is never served workspace-wide. Anything else is invalid and refused. |
| `x-akf-valid-from`, `x-akf-valid-until` | RFC 3339 instant or `YYYY-MM-DD`. The item is served in `[valid-from, valid-until)`. `valid-until` must be later than `valid-from`. |
| `x-akf-review-due` | When a person must have reviewed the item again. |
| `x-akf-supersedes` | List of items this one replaces (id, path or `kb://` URI). Each must be in the tree and there must be no cycle. The older item's `status` is changed in Git by a pull request. A curator `retire` decision is one way to do that: it writes a tombstone (`status: deprecated`, or `x-akf-status: retired` on a skill) with a reason and a last-verified stamp, and it does not delete the path. A skill retirement waits for a person. A non-skill retirement follows [ADR 0009](../adr/0009-non-skill-auto-merge.md) when that flag is on. Nothing deletes the file in place. |
| `x-akf-criticality` | `critical` raises the stale policy for this item. It cannot lower it. |
| `x-akf-id` | An explicit stable id. Two items with one id or one URI are refused. |
| `x-akf-claims` | Up to 20 declared claims: `predicate`, `value`, `quote` (exact text in the item), optional `subject`, `scope`, `valid_from`, `valid_until`. |

`last_reviewed` is not a field. It is the newest `verified` event whose `by` starts with `human:` and is not older than `generated`. Indexing never sets it.

An item without these fields is **legacy**: it is served, holds no authority, and `kfactory knowledge lifecycle` reports it with `complete: false` and counts it in `legacy_incomplete`. `legacy: true` appears only for a row indexed without a lifecycle block. Add the fields to an item by a pull request.

## Release gate

The structural checks run for every item of a candidate tree: interval, scope and date syntax, dangling or cyclic `x-akf-supersedes`, duplicate id or URI, a declared claim whose quote is not in the item. They reject with the receipt reason `invalid-lifecycle` and the diagnostic code (see `kfactory validate`). With any `lifecycle` field configured, a **new** item (a path the baseline release does not have) must also have an owner, and a declared claim must cite a registered `contract` or `policy` source. Without a `lifecycle` section these two are warnings. An edit of a legacy item is never rejected for missing metadata.

## Authority

Rank comes from `lifecycle.authority` and the registry, never from the item:

```yaml
lifecycle:
  authority:
    - {id: movement-contract, domain: "", predicate: dedupe-key, sources: [distributed-systems], precedence: 100}
```

A claim has `precedence` of a rule when its item cites a source named by that rule for the claim's domain and predicate, **and** the registry classifies that source as `contract` or `policy`. Otherwise its rank is 0 and it is a lead. A document, a feedback record, an experience event and a model have no way to raise it.

### Resolution table

| Situation | Result |
|---|---|
| Values equal after the pattern's normalization | duplicate, no conflict |
| Different entities, predicates or domains | unrelated |
| Same entity and predicate, different scopes (neither unknown) | scoped exception, no conflict |
| Same scope, validity intervals do not overlap | valid version change, no conflict |
| Same scope, overlapping validity, different values, one value holds the highest rank | **correction candidate** for the items that state another value |
| ... two values share the highest rank | escalated, `equal-authority` |
| ... the highest rank is 0 | escalated, `no-authority` |
| Either claim has an unknown scope or an unreadable validity | escalated, `unknown-scope` or `unknown-time` |

Precedence is compared only inside one domain, entity and predicate, so a policy never outranks a contract about another predicate. Recency is never a tie-break. A conflict has a stable signature over its group and its claim ids, so repeating the scan, or running it twice at once, changes nothing.

### Examples

A contract page (registered `contract` source, rule above) says `eventId` and a wiki page says `movementId` for the same entity: one conflict, a correction candidate whose target is the wiki page. A reviewer-approved pull request fixes the wiki page. Two contract pages disagree: one conflict, escalated to the owners of both pages, with a review task. The status word `PENDING` in the ledger service and `POSTED` in the billing service: no conflict.

## What happens to a conflict

`kfactory knowledge scan` (and the daily curation pass) records conflicts. With `learning.discovery_enabled`, each distinct open conflict becomes one `knowledge-conflict` candidate and one gap on the shared outbox, in the contradiction category. The gap states what is known and that no value is chosen unless configured precedence names one. The curator still has to ground any change in a verified quote of pinned authoritative evidence and abstains on conflicting authoritative sources (`conflicting-sources`). A person merges. A conflict is resolved when a later release no longer contains the disagreement.

## Review and expiry policy

- A review task opens `lifecycle.review_lead` (14 days) before `x-akf-review-due`, and for an item already overdue. It closes only when the active release shows a later review date and a human verification inside the window, or when the item is gone.
- `valid-until` ends serving at that instant. A review date ends the **review day** (the day after, 00:00 UTC).
- After that, ordinary guidance is served with the warning `review-overdue` until `lifecycle.ordinary_max_overdue` (365 days) and is then denied. Critical guidance (data-access pages, `critical_types`, `x-akf-criticality: critical`) is denied once the grace (`critical_grace`, default 0) ends. A data-access page keeps its contract window (`data_access.review_grace`).
- The earliest of these wins. Every read applies it. No exception is silent or permanent: to extend an item, review it and merge a pull request that moves its date.

## Withdrawal

```bash
kfactory knowledge withdraw --uri kb://bundle/events/foo --reason incident --yes --config <config>
```

Needs `operator.actor_id` and `AKF_OPERATOR_DATABASE_URL`. From the next read: no search or get (HTTP, MCP, explicit revision, baseline or evaluation read) returns it, the curator's pinned tree omits it, no claims are extracted from it and staged promotions fail on the generation. A rollback to a release that carries it is refused (`withdrawn`). It writes nothing to Git.

It ends only in the promotion transaction of a release that carries the URI with different text (title, description or body). Publish a reviewed pull request that fixes or removes the item. A release that carries it unchanged, or without it, does not lift it. After the lift the withdrawn text itself stays denied, at any URI (moving the file does not serve it): a rollback to a release that carries it is refused (`withdrawn`), and a later commit that restores it promotes without serving that item. If the withdrawal was for a source, fix the source (see [Sources](sources.md)). A source revocation (source connectors) needs no withdrawal: its decision already denies the items, and `knowledge_lifecycle_events` records `source-withdrawn` for each.

## Advisory contradiction probe

The conflict rule above only sees typed claims. Two approved sections can still disagree in prose. `kfactory knowledge probe-contradictions` samples what retrieval serves together and asks the curator's model whether two sections of different items contradict each other on a fact the query bears on:

```sh
kfactory knowledge probe-contradictions --from-log 168h --max-queries 50 --max-pairs 100 --out probe.json
kfactory knowledge probe-contradictions --queries critical-queries.txt
```

- It needs `curation.model.enabled` and `curation.model.allow_data_transfer`, because section text goes to the model. The question and both passages are sent as `curator.UntrustedBlock`s with secrets redacted, and the reply must be exactly `{"verdict", "severity", "confidence"}`.
- Verdicts are cached in `contradiction_verdicts` by the two sections' content digests, the judge and the prompt version (`contradiction-v1`). The same two texts are judged once; an edit to either is a new pair. No text is stored.
- The report gives pairs judged and read from the cache, judge errors, the contradiction rate with its Wilson 95% interval, findings by severity (only those at or above `--floor`, default 0.7) and the items in more than one finding.
- Probe queries are not written to the query log.

The report is advice for the owner. Nothing reads a verdict to serve, rank, withdraw or resolve anything: fix a confirmed contradiction with a reviewed pull request, or add a claim pattern so the conflict rule sees it next time.

## Inspect

`kfactory knowledge lifecycle`, `conflicts`, `review-due`: metadata only. History is in `knowledge_lifecycle_events` (append-only) and the audit chain, with reason codes and the policy version (`lifecycle.Policy.Version()`, recorded on claims, conflicts and events).

## For section retrieval, execution replay, remote MCP and the showcase

- Metadata: `lifecycle.Stored` in `knowledge_items.metadata.lifecycle`, and `index.Hit.Lifecycle`.
- Read decision: `knowledge_lifecycle_ok(metadata, now)` and `knowledge_withdrawn(ws, uri, title, description, body, strict)`; Go: `index.lifecycleServedSQL`.
- Tables: `knowledge_claims`, `claim_conflicts`, `knowledge_lifecycle_events`, `knowledge_withdrawals`, `review_tasks`.
- Go: `governance.Store{Scan, Schedule, Withdraw, Items, Conflicts, ReviewTasks, Acknowledge, Metrics}`, `governance.LiftTx`, `governance.WithdrawnInTx`, `claims.Extract`, `claims.Detect`, `claims.Classify`.
- Replay permission checks use the same read path, so a withdrawn item is denied in a replay. A pinned historical read is not an exemption.
- Section retrieval: `knowledge.context`, section search, caveat and referenced-item reads and the vector pool use `index.lifecycleServedSQL` and `sourceWithdrawnSQL` in the same statement as every other read, so a withdrawn, expired or stale-critical item never enters assembled context, an omitted count or an embedding request. See [Retrieval](retrieval.md).
