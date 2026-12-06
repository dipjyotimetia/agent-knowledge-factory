package postgres

import (
	"context"
	"fmt"
)

// grantRetention is the retention and erasure block (migration 033).
//
//   - knowledge_releases stays append-only except pruned_at, which retention
//     sets when it deletes a superseded release's staged index rows.
//   - Finished publication operations with no receipt and no candidate, done
//     source sync requests and old source webhook receipts are operational
//     rows retention may delete.
//   - erasure_requests is readable by the runtime role. Only the operator role
//     inserts a row or records a re-apply. The guard trigger enforces both.
func grantRetention(ctx context.Context, db *DB) error {
	for _, statement := range []string{
		"GRANT UPDATE (pruned_at) ON knowledge_releases TO akf_app",
		"GRANT DELETE ON publication_operations, source_sync_requests, source_webhook_receipts TO akf_app",
		"GRANT SELECT ON erasure_requests TO akf_app",
		`DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator') THEN
				GRANT INSERT ON erasure_requests TO akf_operator;
				GRANT UPDATE (reapplied_at) ON erasure_requests TO akf_operator;
			END IF;
		END $$`,
	} {
		if _, err := db.pool.Exec(ctx, statement); err != nil {
			return fmt.Errorf("grant retention: %w", err)
		}
	}
	return nil
}
