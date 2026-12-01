-- Webhook replay is keyed on the signed payload, not only the unsigned delivery id.
-- Old rows keep NULL event and payload_digest and are ignored by the partial index.
ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS event text;
ALTER TABLE webhook_deliveries ADD COLUMN IF NOT EXISTS payload_digest text;
CREATE UNIQUE INDEX IF NOT EXISTS webhook_deliveries_payload_once
  ON webhook_deliveries (workspace_id, event, payload_digest) WHERE payload_digest IS NOT NULL;
