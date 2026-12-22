# Publication and bootstrap

Publication is a durable queue and candidate evaluator with persistent hold,
rollback and quarantine controls. Every new workspace starts held, and public
retrieval needs an active verified release. For an emergency or a recovery, use the
[rollback and recovery runbook](rollback.md).

Configure the workspace with its full GitHub owner and repository, its actual
default branch, a GitHub App installation, a pinned allowlist and a retrieval
suite. The stored workspace repository must match the GitHub App
configuration before events are accepted.

Run `kfactory index --bootstrap` with the workspace's app configuration. The
command returns a pending operation ID. The worker resolves the default branch,
validates a complete immutable tree and records a private evaluation receipt.
A held operation cannot change the active pointer. A missing or invalid required
suite keeps the pointer unchanged.

## Bootstrap verification and first activation

1. Configure `operator.actor_id` and `AKF_OPERATOR_DATABASE_URL` (the
   `akf_operator` role) on an operator workstation. See the
   [operations guide](../operations-guide.md).
2. Run `kfactory index --bootstrap`, then `kfactory publication status`. Expect
   `mode held`. A workspace with no verified release shows
   `retrieval unavailable`. Search returns HTTP 503 `retrieval_unavailable`,
   never a staged revision.
3. Inspect the held operation and its receipt (`publication_operations`,
   `publication_receipts`). Fix configuration and request again if it was rejected.
4. Run `kfactory publication resume --reason remediation-reviewed
   --expected-generation <n> --yes`. Resume validates the current default-branch
   head against an empty baseline when no release exists: structure, secrets,
   current source authority, and critical retrieval. It queues one promotion.
   The worker installs the first release and retrieval becomes available.
5. A workspace that already has a verified release resumes the same way. The
   previous release stays active until the queued operation promotes.

Proof is recorded per release after reconciliation.

Inspect `publication_operations` and `publication_receipts` through a scoped
operator connection. Re-enqueue after fixing a rejected configuration. Worker
restarts reclaim expired leases. If the stage and inputs still match, the worker reuses the immutable receipt. Retention removes expired private staging bytes. The next reconciliation recovers committed
release-to-PR links even if the worker stopped after installing the index.
Investigate history divergence in Git before requesting another release.

The worker enqueues a `reconcile` operation every minute. When a receipt for
the same head, baseline, generation, policy, dataset and evaluator passed while
the workspace is held and is less than 6 hours old, or was rejected and is less
than 30 minutes old, that reconcile finishes `held` or `rejected` without
staging or scoring again. A rollback therefore costs one gate run for the held
head every 6 hours, not one a minute, and a head rejected because evidence was
briefly unavailable (`source-access`, `claim-evidence`) is evaluated again
within about 30 minutes. A push, an operator request (`kfactory release`), a
resume or changed inputs evaluate at once. Changes the receipt does not bind,
such as a newly registered source or a newly synced version, are picked up by the next
reconcile after those windows, or at once by an operator request. Both windows
are constants in `internal/publication/service.go`, not configuration.

One run is bounded at 4 minutes, inside its 5-minute lease. The run's result
(retry, rejection, hold) is written with its own short deadline, so a run that
times out still counts toward `AKF_PUBLICATION_MAX_ATTEMPTS` and a failed
`resume` returns the workspace to held. A transient failure caused by the
worker shutting down is requeued at once and gives its attempt back, so
repeated deploys do not exhaust a healthy operation. A bad
`AKF_PUBLICATION_MAX_ATTEMPTS` or `AKF_ALLOW_URI_PREFIX_CHANGE` value stops
the process at startup. The terminal write is fenced by the
lease token: a worker whose operation was reclaimed by another cannot
overwrite it. Retention removes finished `held` operations with no receipt,
like `rejected`, `promoted` and `superseded` ones.

Only an explicit entry in `gap_retrieval_cases` may establish targeted
retrieval proof. Link the workspace, gap and case ID before the applicable
release, as the operator:

```sh
kfactory eval link --config CONFIG --retrieval --gap GAP_ID --case CASE_ID
```

The case must exist in the benchmark at `curation.retrieval_cases`. The link is
append-only and audited. The curator never creates it. An exact published PR without retrieval proof remains published, and every later
promotion whose head still contains its merge checks the gap again against that
release's comparison, so a later release that does fix it verifies it.

For a revised PR, the gate checks the current immutable head. A change outside
the grounded proposal blocks that head. Prepare a new grounded proposal for a
substantive reviewer edit before relying on it for gap reconciliation.

A normal default-head advance requeues evaluation against the newest tree.
Divergent history needs operator review. Default-branch direct changes still
pass the corpus, source, claim and retrieval gates. New claims without an
approved proposal or contract or policy support are left out, as the next
section says.

## A change is left out of a release (`withheld`)

The gate compares each merged file with what the active release serves. A
file whose change has no valid evidence is left out, and everything else is
released ([ADR 0030](../adr/0030-stored-evidence-and-withheld-changes.md)).
Agents keep reading the file's last approved text; a new file is not served.
`AKFPublicationWithheld` fires while any file is left out.

```sh
kfactory publication status --config CONFIG
# withheld 1
# withheld_file "runbooks/refunds.md" reason=claim-evidence serving=<sha> proposal=none
```

| Reason | Meaning | What to do |
|---|---|---|
| `claim-evidence` | No current contract or policy source supports the new text | Register or sync the source that does, or correct the page |
| `source-access` | The page cites a version that is not stored, registered or shareable | `kfactory sources status`, fix the source, then `kfactory sources sync`; or cite another source |
| `unvalidated-proposal` | A merged curator pull request no longer validates against the evidence it recorded | Restore access to that evidence, or revert the merge and let the gap be investigated again |

When the evidence is valid again, the next reconcile releases the file at the
same commit, within about a minute; no new commit is needed. A pull request
that edits a withheld file is refused with `withheld-path` until then, because
it builds on text nobody could validate: revert the text or make its evidence
valid first. A pull request opened before the withheld text was merged, and
that does not touch the file, is evaluated normally. The gap behind a withheld curator change stays open.

How a page cites its evidence decides what happens when a source moves:

- `github://owner/repo/path` (no commit) means the current version. New text
  is checked against the version last synced.
- `https://github.com/owner/repo/blob/<commit>/path` means exactly that
  version. It keeps supporting the page after the pin or the branch moves.

These are not left out but reject the whole release: a page that did not
change and cites a revoked source (`source-revoked`: merge a change that
removes the page or the citation), quarantined text that is still in Git or
that would be served in place of a withheld file, a failed retrieval, structure
or secret check, and any ungrounded page in the first release. After a
quarantine that left nothing to serve, the next release counts as a first one:
text that an earlier release left out rejects it with `claim-evidence` until
its evidence is valid or it is reverted. A deleted page is not left out: the critical retrieval cases
decide.

## The first release

Bootstrap requires each indexed concept to cite an available source classified
as contract or policy. The gate reads stored versions, so the worker or
`kfactory sources sync` has to have stored them first. When the suite, source policy, or evaluator
changes, the worker evaluates the current Git SHA against the new inputs and
records a new receipt before treating it as current.

## Non-skill auto-merge and revert

`publication.auto_merge_non_skill` defaults to false. Skills and scripts are
never included. The gates, the kill switch and the GitHub settings are in
[ADR 0009](../adr/0009-non-skill-auto-merge.md).

To stop further auto-merge, set `AKF_AUTO_MERGE_KILL=1` and restart the worker.
The next review check disables a GitHub auto-merge that has not completed.

To undo a change that already merged:

1. Open a human pull request that reverts the squash commit. The App does not push that revert.
2. If the tree was promoted, run `kfactory publication rollback` (or quarantine) from an operator workstation. The command reads the persisted hold and generation. It is not available on the HTTP API, MCP, or the worker.

The audit actions are `non-skill-auto-merge-enabled`, `non-skill-auto-merge-disabled` and `non-skill-auto-merge-refused`. They record the reason code, the pull request number and counts. They do not record file text. A retire proposal records `knowledge-retire-proposed`.

## Large knowledge repositories

The worker reads a knowledge tree with one tree listing and one tarball
download of the exact commit, then checks every file against its Git blob ID.
A 50,000-file corpus is a handful of API calls instead of one call per file.
If the tarball fails, the worker reads blobs with `AKF_FORGE_BLOB_CONCURRENCY`
parallel calls and the same checks. See
[Security: forge tree reads](../security.md#forge-tree-reads).

Caps (`AKF_FORGE_MAX_TREE_NODES`, `AKF_FORGE_MAX_TREE_BYTES`,
`AKF_FORGE_MAX_FILE_BYTES`) reject a larger tree as `publication-check-failed`
(`ErrUnsafeTree`). Defaults are 50,000 nodes, 512 MiB and 1 MiB per file.

Memory: a verified tree is held as one in-memory map of path to contents. A
release can hold the head tree, the active base tree and, for a pull request,
its base tree; identical Git trees are read once per run. Up to 64 MiB of the
last trees are kept between runs, so the reconcile that runs every minute does
not download an unchanged release again. Budget roughly
3 x `AKF_FORGE_MAX_TREE_BYTES` plus the index build for the worker, or lower
the cap. Streaming publication off the full map is not done yet.

GitHub rate limits: GETs retry on 5xx and network errors with exponential
backoff and jitter, and wait for `Retry-After` or `x-ratelimit-reset` on a 403
or 429 up to `AKF_GITHUB_MAX_RETRY_WAIT`. A longer wait fails the attempt and
the durable publication operation retries on its own schedule
(`AKF_PUBLICATION_MAX_ATTEMPTS`).
