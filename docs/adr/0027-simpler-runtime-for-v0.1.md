# ADR 0027: A simpler runtime for v0.1

**Status:** Accepted  
**Date:** 2026-12-16

## Context

An independent open-source readiness review before the first tagged release
found that a newcomer could not try the factory without three things they
rarely have on day one: a GitHub App with a protected knowledge repository, a
Temporal cluster for five periodic jobs that need none of Temporal's durable
waiting, and PostgreSQL 19 exactly. It also found features that record or
report but gate nothing, and which each cost a table, a command, an
environment variable or a ranking path to keep correct.

[ADR 0023](0023-simplification-within-the-hard-rules.md) section 1 proposed
moving the periodic jobs off Temporal; this record implements it and makes
three related changes. None of them relaxes an evidence, approval,
workspace-isolation, secret-redaction or publication-control gate.

## Decision

### 1. Periodic jobs run from a lease-fenced table, not Temporal schedules

The curation drain, retention, source sync, learning discovery and
re-embedding were Temporal schedules that started a workflow each tick. They
are now jobs in [`internal/jobs`](../../internal/jobs/jobs.go), run by the
worker from `scheduled_jobs` (`migrations/012_scheduled_jobs.sql`), one row
per workspace and kind, under forced row-level security.

- A claim succeeds only when the job is due and holds no live lease; it sets
  a new lease token. Every renewal (each third of the two-minute lease) and the
  final write check that token, so a worker that lost its lease cannot record
  an outcome, and its run is cancelled.
- A crashed worker's lease expires and another replica takes the job. A failed
  run is retried after five minutes. Each job's work is idempotent, as each
  workflow's activities were.
- Model and HTTP calls in a job run in the job, not in workflow code. AGENTS.md
  now reads: model calls and HTTP I/O run in Temporal activities or in a
  lease-fenced batch job, never in workflow code.
- `InvestigateGapWorkflow` stays on Temporal: it waits for a reviewer for days
  and is signalled, which is what Temporal is for.
- `kfactory jobs` lists the jobs, their next run, last outcome and lease.

Eight recorded histories and the `sync-cancel-stops` version marker went with
the removed workflows. A deployment that ran an earlier build can delete the
`akf-*-<workspace>` schedules with `temporal schedule delete`; they start
workflows the new worker no longer registers.

### 2. Local mode: publish a folder with no GitHub App

`workspace.knowledge_dir` (or `AKF_KNOWLEDGE_DIR`) replaces
`knowledge_owner` and `knowledge_repo` with `publish.Local`, a read-only forge
over a folder. A revision is the SHA-1 of the folder's paths and bytes; each
revision seen is kept under `.akf-state` in the folder, so a published release
still reads after the folder changes and rollback can tell ancestry by the
order revisions were seen in. Hidden files, symbolic links, non-UTF-8 content
and trees over the forge limits are refused as for a Git tree.

- The release gate, the evidence rules and the hold are unchanged. A new
  workspace is held; `kfactory index --bootstrap --run` validates the folder
  in-process and `kfactory publication resume` publishes it. A later edit with
  no grounding evidence is rejected, exactly as a direct push to the default
  branch is.
- Local mode has no review host, so no pull request is opened and the curator
  does not run. `factory-worker` refuses a local workspace.
- It is for one operator trying the factory on their own knowledge. A shared
  deployment uses the GitHub App, whose branch ruleset is what makes a human
  review every change.

### 3. PostgreSQL 17 to 19

The schema uses nothing that only 19 has; the one difference found was the
text-search configurations added in 19 (`esperanto`, `estonian`, `polish`),
which 17 and 18 refuse. The preflight accepts majors 17 to 19
(`MinPostgresMajor`, `MaxPostgresMajor`), and CI runs the full suite on each.
Compose, the release job and kind stay on 19. pgvector 0.8.7 or later is still
required. This widens [ADR 0022](0022-postgresql-19-and-ann-recall.md), whose
ANN decisions stand.

### 4. Advisory features that gate nothing are removed

- The contradiction probe (`kfactory knowledge probe-contradictions`,
  `internal/governance/probe`, the `contradiction_verdicts` table of the
  retired migration 011). It asked a model about prose conflicts and resolved
  nothing; typed claim conflicts are still detected and reviewed.
- Benchmark harvesting (`kfactory eval harvest`, `internal/evaluations/harvest`).
  It wrote candidate cases to a file for review; writing cases by hand is
  unchanged.
- Rarity-weighted coverage (`SEARCH_COVERAGE_WEIGHTING=rarity`). It was off by
  default and showed no gain on the banking benchmark.
- The replay keep statistics (`internal/evaluations/replay/keep.go`), which no
  path read. Restored by [ADR 0029](0029-strategy-ablation-on-task-outcomes.md),
  whose strategy ablation reads them.

Notifications, the review SLA, erasure and legal hold stay: each is either
written in the promotion transaction, part of workflow code, or a compliance
obligation.

## Consequences

- A newcomer needs PostgreSQL 17 or later with pgvector and a folder of
  Markdown to see search over MCP; Temporal and a GitHub App are needed only
  for the curation loop ([getting started](../getting-started.md)).
- The worker owns one more loop. Its correctness rests on the lease token,
  covered by `internal/jobs` tests for exclusive claim, fencing, takeover of an
  expired lease, and paused jobs.
- Migration numbering has a gap at 011. Before `v0.1.0` that is allowed; a
  database built from an earlier `main` keeps an unused
  `contradiction_verdicts` table until it is recreated.
- Test names keep their historical numeric prefixes (`Test38A...`); they are
  identifiers, not references.
