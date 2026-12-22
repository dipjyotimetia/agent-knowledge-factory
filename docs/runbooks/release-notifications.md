# Release notifications

Consumers that cache knowledge (agents, search front ends, downstream
indexes) can be told when a new release is published instead of polling
`GET /v1/workspace`. The worker sends a signed HTTPS `POST` to each configured
webhook after every release promotion. It is off unless configured. Security
properties are in [security.md](../security.md#release-notifications-outbound-webhooks).

## Configure

```yaml
notifications:
  webhooks:
    - name: search-frontend           # lowercase id, used in delivery state
      url: https://hooks.example.com/akf/releases
      secret: env:AKF_NOTIFY_SEARCH_SECRET   # or file:/absolute/path
  interval: 15s                       # optional, 1s to 1h
  max_attempts: 10                    # optional, 1 to 50
```

Set `AKF_NOTIFY_SEARCH_SECRET` in the worker's environment (a secret store
reference, never a literal in the config file). The worker refuses to start if
a referenced variable is empty, and config load refuses a non-https URL, a URL
with credentials or a literal secret.

Turning notifications on makes promotion write an outbox row in the promotion
transaction (`release_notifications`). Releases promoted while
notifications were off are not notified.

## What a subscriber receives

```http
POST /akf/releases HTTP/1.1
Content-Type: application/json
User-Agent: akf-release-notifier/1
X-AKF-Event: release.published
X-AKF-Delivery: 6f1c0f0e-...           # notification id, same on every retry
X-AKF-Timestamp: 1767225600            # Unix seconds of this attempt
X-AKF-Signature-256: sha256=9b1d...

{"event":"release.published","notification_id":"6f1c0f0e-...","workspace_id":"banking",
 "release_sha":"<40-hex>","generation":42,"published_at":"2026-01-01T00:00:00Z","withheld":0}
```

`withheld` counts the merged files the release leaves out because they have no
valid evidence ([publication](publication.md#a-change-is-left-out-of-a-release-withheld)).

Verify before acting:

1. Reject a timestamp more than five minutes from your clock.
2. Compute `hex(HMAC-SHA256(secret, timestamp + "." + raw_body))` and compare
   it with the header value after `sha256=` in constant time.
3. Dedupe on `X-AKF-Delivery`: delivery is at least once.
4. Treat the message as a hint. Re-read the active release through the API
   (`GET /v1/workspace` returns `published_sha`) before trusting it, and
   ignore a `generation` lower than one you already processed.

Answer any 2xx to acknowledge. Anything else, a timeout, or a refused
connection is retried with backoff (30 s doubling to 1 h) until
`max_attempts`, after which the delivery is marked `failed`. Redirects are not
followed.

## Operate

Delivery state (operator SQL, as the installer or operator role):

```sql
SELECT n.git_sha, n.generation, d.subscriber, d.state, d.attempts, d.last_status, d.last_error, d.next_attempt_at
FROM release_notification_deliveries d
JOIN release_notifications n ON n.workspace_id = d.workspace_id AND n.id = d.notification_id
WHERE d.workspace_id = 'banking'
ORDER BY n.published_at DESC LIMIT 20;
```

`last_error` is a code: `status` (non-2xx, see `last_status`), `timeout`,
`transport`, `refused` (the host resolved to a private, loopback or metadata
address, or is not the configured host).

Metric: `akf_release_notification_deliveries_total{result="delivered|retry|failed"}`.

To redeliver a failed notification after fixing the subscriber:

```sql
UPDATE release_notification_deliveries
SET state = 'pending', attempts = 0, next_attempt_at = now()
WHERE workspace_id = 'banking' AND subscriber = 'search-frontend' AND state = 'failed';
```

Rotate a secret by changing the environment value and restarting the worker;
subscribers should accept the old and the new secret during the switch.
Renaming a subscriber starts its delivery state afresh (the last seven days
are fanned out again). Rows older than 30 days are pruned automatically.

Rollback and quarantine are operator actions on the CLI and do not send
notifications. Tell consumers through your own channel after one.
