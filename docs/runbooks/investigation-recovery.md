# Investigation recovery

How investigation attempts are scheduled, parked and resumed, and what to do
when an external call's result is ambiguous. Publication recovery (hold,
rollback, resume, quarantine) is in the [rollback and recovery runbook](rollback.md).

- Intake and the scheduled scan use the same canonical gap queue. Workers
  recover queued starts after restart. The default workspace limit is four
  running or reviewing attempts. A schedule skips a tick if its previous run is
  in progress. The drain pages 50 gaps at a time and continues as new after up
  to 10 pages. Retention runs in a separate workflow.
- The worker records a reminder in the audit log after seven days and parks the
  attempt after 30 days by default. Parked attempts release a slot and keep the
  PR. Use `kfactory curate --resume <attempt-id>` to resume an exact parked
  review. The command fails if no slot is available. An externally merged PR
  remains recoverable by publication while its investigation is parked.
- Curator budget reservations (`curator_budgets`) and PR requests are written
  before their external calls. An interrupted model call stays counted, and a
  retry takes a new reservation within the attempt's budget. A PR retry verifies repository, deterministic branch,
  pinned parent and full tree. If retries exhaust while a PR may exist, inspect
  the saved operation and branch before taking any manual action. The system
  blocks a fresh attempt for that gap while the external result is ambiguous. A confirmed stale-base preflight waits for a new release and requeues the gap.
- Expired activity leases can be reclaimed. The database fences writes made
  with a previous token. Source bodies linked to a live attempt are retained
  while it is active or parked. Retention clears expired bodies once all linked
  attempts are terminal and keeps the digest links for provenance.
- Drain outstanding investigations before changing the pinned source or
  curation configuration. The new policy version rejects activity inputs pinned
  to a different configuration. Use the saved policy to complete those reviews.
