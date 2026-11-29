# Event verification runbook

This is a synthetic, reviewer-owned runbook for the banking demo. It is recorded test data and is not part of the distributed-systems repository.

Run `validate_event_schema` against the movement-lifecycle-v1 schema before publishing a test event.

Run `check_dedupe_key` to confirm that repeated events share one `eventId`.
