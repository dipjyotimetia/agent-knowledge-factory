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
- An attempt that infrastructure cut short (the provider stayed unavailable or
  rate limited, or the wall time ran out) completes with result
  `no-proposal-transient` and leaves the gap triaged. An attempt whose step
  outlasted its retries on a database, forge, source or provider failure, a
  timeout, an exhausted step budget or a permission or credential problem
  ends `failed` with result `activity-failed-transient`, and its gap returns
  to `triaged` (from new, triaged, investigating or proposal-ready); only a
  deterministic verdict (validation, identity, workspace, a forge refusal of
  the request) fails the gap. The drain offers either kind again once that
  attempt ended at least an hour ago, up to three attempts per gap; the drain
  runs every `CURATION_INTERVAL` (24 hours by default), so the retry follows
  the next drain. An exhausted token or call budget or a provider refusal
  also leaves the gap triaged, but it would repeat, so the drain does not
  retry it. Either way an operator can start another attempt with
  `kfactory curate --gap <gap-id>`.
- Before the curator runs, the prepare step compares the default branch head
  with the attempt's pinned release. If the branch has moved past it (a merge
  not yet released, or one the release gate rejected), nothing the attempt
  proposes could be opened, so it ends `failed` with result `stale-base` and
  a new attempt waits, queued, for the next release; no evidence is fetched
  and no model budget is spent. An open step that finds the base moved ends
  the same way. Both are audited (`attempt-failed`, reason `stale-base`).
- After three attempts in a row end `activity-failed-transient` within 15
  minutes, no queued attempt is promoted until that window has passed, so one
  outage does not spend the whole queue's evidence fetches and model budgets.
- Pinned evidence is decided per source before it is fetched, with the same
  `source_access_allowed` decision serving and publication use. A source that
  is not shareable, whose attestation or permission check lapsed, or that is
  retired or unregistered is not fetched and nothing of it is stored. A fetched
  document that is incomplete, over 1 MiB, holds a NUL byte or a secret,
  conflicts with a stored version, or whose object is revoked or tagged is
  skipped. Each skip is audited (`evidence-skipped`, with source, location and
  reason) and the attempt goes on with the rest. Evidence whose source stops
  being shareable after it was stored is left out when it is read.
- The worker reconciles live attempts with Temporal one page (200 attempts)
  per pass, remembering where it stopped: while a pass is part-way through the
  list it takes the next page a few seconds later, and once it reaches the end
  it waits five minutes and starts again. A slow Temporal therefore delays the
  later pages but never starves them.
  An attempt whose workflow failed, timed out or completed without recording
  an end is ended `failed`; one whose workflow was cancelled or terminated is
  ended `cancelled`. Either frees its slot and the gap. An attempt whose
  workflow Temporal does not know (a wiped development server, or a worker
  pointed at another namespace) is not ended: its dispatch is cleared, the
  audit log records `attempt-redispatch`, and the next dispatch starts its
  workflow again. Its steps are idempotent, and an attempt in review or parked
  restarts review-only. Reconciliation acts only on the dispatch it listed, so
  an attempt retried or dispatched again in the meantime is left alone. A
  failure on one attempt does not stop the others.
- The worker records a reminder in the audit log after seven days and parks the
  attempt after 30 days by default. Parked attempts keep the PR, and the worker
  still checks it hourly: a merge completes the attempt and a close or reject
  ends it, exactly as in review. A forge error on a routine parked check is not
  a failure; the next check tries again. A parked pull request is never newly
  armed for auto-merge. Use `kfactory curate --resume <attempt-id>` to resume an
  exact parked review. The command fails if every running slot is in use. An
  externally merged PR remains recoverable by publication while its
  investigation is parked.
- A rejected review is recorded first. As soon as the check receives the
  reject signal, before it reads GitHub, the audit log records
  `proposal-decline-requested`; once the check sees the PR is not merged, the
  proposal becomes `rejected` and the audit log records `proposal-declined`
  (a merge seen first still wins). From the first of these on, the proposal is
  never armed for auto-merge again, by review, by a stored decision or by a
  retried open step, and while the opt-in is on every such step tries to
  disable auto-merge on it. The check then
  disables GitHub auto-merge on the open pull request when non-skill auto-merge
  is on or was armed, so it cannot merge later. The rejection completes only
  after that succeeds. A failed disable is audited
  (`non-skill-auto-merge-refused`, reason `disarm-failed`) and the next hourly
  check tries again; after 24 failed checks the attempt ends
  `pending-pr-failed` and the gap stays blocked. This also happens when
  GitHub cannot be read at all. `kfactory curate --gap <gap-id>` then resumes
  the disable and closes the rejection under the attempt's own policy (it needs
  no free running slot and is allowed after a configuration change); or
  disable auto-merge on the PR by hand. A rejection through
  `POST /v1/gaps/{id}/approval` is persisted in that request, before the API
  answers: the audit log records `proposal-decline-requested` with the
  reviewer's actor id, role, request id and reason (at most 1000 bytes; a
  reason that matches a secret pattern is refused, personal data is masked).
  The workflow is then only woken; a lost wake-up is picked up by the next
  hourly check. `proposal-declined` and the gap's move to `rejected` carry the
  same actor. An attempt that already ended `pending-pr-*` can still be
  rejected; `kfactory curate --gap` then completes it. A merged proposal
  answers 409, a gap with nothing in review 404. `merge_sha` on a `merged`
  decision is ignored: the release queue verifies the merge from the forge.
- If GitHub auto-merges a declined PR anyway (every disable failed, or
  auto-merge was enabled by hand), the proposal stays `rejected` and no merge
  link is recorded for it. The attempt's next check sees the merge and ends
  the attempt `merge-observed`, but the release gate treats the merged diff as
  an unapproved direct push: it rejects it (`claim-evidence`) unless each
  change is grounded in pinned contract or policy evidence. The published
  pointer does not move, and every later release is rejected too until the
  merge is reverted. The gap stays `awaiting-review`. To recover, open a pull
  request that reverts the merge commit on the default branch and merge it;
  the next release then passes the gate. Then decide the gap (reject it with
  the gap approval endpoint, or start a new attempt with `kfactory curate
  --gap <gap-id>` if the knowledge is still wanted).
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
  attempt's open step. The step runs the evaluation gate again under the
  current release: if the gate rejects the candidate no PR is opened. If the
  base has moved since the attempt was prepared, the step only asks GitHub for
  the PR on the attempt's deterministic branch and adopts it, never opening a
  new one; an adopted PR is never armed for auto-merge (audited
  `proposal-evaluation-stale`), and with no PR the base is stale and the gap is
  requeued. Until the step has run, ending the attempt keeps
  the gap blocked. The command fails if a running slot is not free, and fails
  with "pinned to an older curation policy" when the configuration changed
  since the attempt was prepared (see below).
- Expired activity leases can be reclaimed. The database fences writes made
  with a previous token. Source bodies linked to a live attempt are retained
  while it is active or parked. Retention clears expired bodies once all linked
  attempts are terminal and keeps the digest links for provenance.
- Drain outstanding investigations before changing the pinned source or
  curation configuration. Every curation step (prepare, open) runs only under
  the current policy version. An attempt pinned to an older version:
  - in review or parked keeps watching its PR under its own version. It can be
    found for a reject, reminded, parked, resumed, and a merge is captured and
    published; reconciliation can end or redispatch it.
  - running and dispatched continues until its next curation step, which is
    refused; the workflow then ends it `failed` (or `pending-pr-failed` if a PR
    may exist).
  - queued is cancelled (result `policy-changed`) by the next reconciliation,
    and the drain offers its gap again under the new policy.
  - running but not dispatched (for example after a redispatch) is ended
    `failed` by reconciliation once it has waited 10 minutes since it was
    promoted, since it could never be dispatched.
  - ended `pending-pr-*` cannot be retried with `kfactory curate --gap` under
    the new configuration, because its open step could open a PR the new
    policy never vetted. Restore the configuration it was prepared with to
    retry it.
