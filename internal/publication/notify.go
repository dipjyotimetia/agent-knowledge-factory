package publication

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// insertReleaseNotification writes the outbox row of a promotion in the
// promotion transaction, after the published pointer moved, so a notification
// exists exactly when the release is published. The generation is the one the
// pointer move produced. The row carries no knowledge content.
func insertReleaseNotification(ctx context.Context, tx pgx.Tx, workspace, releaseID, sha string, withheld int) error {
	_, err := tx.Exec(ctx, `INSERT INTO release_notifications(workspace_id,id,release_id,git_sha,generation,withheld)
        SELECT id,$2,$3,$4,publication_generation,$5 FROM workspaces WHERE id=$1`, workspace, uuid.NewString(), releaseID, sha, withheld)
	return err
}
