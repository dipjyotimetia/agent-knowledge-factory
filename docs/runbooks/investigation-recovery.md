# Investigation recovery

How investigation attempts are scheduled, parked and resumed, and what to do
when an external call's result is ambiguous. Publication recovery (hold,
rollback, resume, quarantine) is in the [rollback and recovery runbook](rollback.md).

- Intake and the scheduled scan use the same canonical gap queue. Workers
  recover queued starts after restart. The default workspace limit is four
  running attempts. Attempts in review or parked do not take a slot, so an
  unreviewed pull request does not starve new work. A schedule skips a tick if
  its previous run is in progress. The drain pages 50 gaps at a time and
  continues as new after up to 10 pages. Retention runs in a separate workflow.
- A transient abstention (the attempt completed with no proposal, for example
  because the model was unavailable) leaves the gap triaged. The drain offers
  it again once the last attempt is at least an hour old, up to three attempts
  per gap. After that the gap waits for an operator.
- Every five minutes the worker reconciles live attempts with Temporal. An
  attempt whose workflow is gone, failed, timed out or completed without
  recording an end is ended `failed`; one whose workflow was cancelled or
  terminated is ended `cancelled`. Either frees its slot and the gap. A
  workflow ID can be reused only after a failed run, so a dispatch never
  replaces a run that is still going.
- The worker records a reminder in the audit log after seven days and parks the
  attempt after 30 days by default. Parked attempts keep the PR, and the worker
  still checks it hourly: a merge completes the attempt and a close or reject
  ends it, exactly as in review. Use `kfactory curate --resume <attempt-id>` to
  resume an exact parked review. The command fails if every running slot is in
  use. An externally merged PR remains recoverable by publication while its
  investigation is parked.
- A rejected review also disables GitHub auto-merge on the open pull request
  when non-skill auto-merge is on or was armed, so it cannot merge later.
- Curator budget reservations (`curator_budgets`) and PR requests are written
  before their external calls. An interrupted model call stays counted, and a
  retry takes a new reservation within the attempt's budget. The PR title and
  body are clipped to GitHub's limits and checked before the reservation is
  written. A PR retry verifies repository, deterministic branch, pinned parent
  and full tree. A GitHub rate limit (429, or a 403 that GitHub marks as a rate
  limit) is retried after the wait GitHub asks for; a permission 403 is final.
  If retries exhaust while a PR may exist, the attempt ends `pending-pr-*` and
  the system blocks a fresh attempt for that gap. Inspect the saved operation
  and branch, then run `kfactory curate --gap <gap-id>`: it reopens that
  attempt's open step, which adopts the PR on the deterministic branch or opens
  it. The command fails if a running slot is not free. A confirmed stale-base
  preflight waits for a new release and requeues the gap.
- Expired activity leases can be reclaimed. The database fences writes made
  with a previous token. Source bodies linked to a live attempt are retained
  while it is active or parked. Retention clears expired bodies once all linked
  attempts are terminal and keeps the digest links for provenance.
- Drain outstanding investigations before changing the pinned source or
  curation configuration. The new policy version rejects new work pinned to a
  different configuration. An attempt already in review, parked or orphaned
  keeps its pinned policy version: it can still be reviewed, reminded, parked,
  resumed and ended, and reconciliation can end it.
