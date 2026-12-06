# Review SLA escalation

A curator pull request waits for a human. Without a review SLA the
investigation workflow checks it hourly, records a reminder after
`curation.review_reminder` (default 7 days) and parks the attempt after
`curation.review_expiry` (default 30 days). Nobody is asked to review.

`review.escalate_after` adds one escalation per review window. It is off by
default and does not change the reminder or parking.

## Configure

```yaml
review:
  escalate_after: 72h          # at least 1h; empty or 0 is off
  reviewers: [alice, bob]      # optional GitHub logins
  team_reviewers: [knowledge-owners]   # optional team slugs
```

The GitHub App needs `pull_requests: write` (already required to open curator
pull requests). Logins must be collaborators and teams must have access to the
knowledge repository, or GitHub refuses the request (recorded as `refused`).

## What happens at the deadline

On the first hourly check after the pull request has been in review for
`escalate_after`:

1. The worker re-reads the attempt and the pull request. If it is no longer
   in review, or the pull request is merged or closed, nothing happens: the
   normal review check handles it.
2. If reviewers or teams are configured, it asks GitHub for them on that pull
   request (`POST .../pulls/{n}/requested_reviewers`). It only requests. It
   never approves, closes, merges or comments.
3. It writes an audit event `review-sla-escalated` on the attempt with the
   pull request number, the result and the configured reviewers.
4. It increments `akf_review_escalations_total{result}`:
   `requested`, `audited` (no reviewers configured), `refused` (not an open
   curator pull request, or GitHub refused the reviewers) or `error`
   (transient; retried at the next hourly check).

It runs once per review window: the audit event is keyed by the attempt and
its review clock, and the workflow carries the clock it escalated for.

## Check

```sql
SELECT created_at, object_id AS attempt, object_revision AS review_since, details
FROM audit_events WHERE workspace_id = 'banking' AND action = 'review-sla-escalated'
ORDER BY created_at DESC LIMIT 20;
```

## Upgrade and rollback

The workflow change is behind `workflow.GetVersion("review-sla-escalation")`
and is reached only when the review check activity reports a due deadline, a
field older histories do not have. Running investigations replay unchanged,
and with `escalate_after` unset the activity never reports one. To turn it off,
remove `review.escalate_after` and restart the worker.
