package publication

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Release pruning (knowledge_releases.pruned_at). Retention deletes the staged index rows of
// a superseded release once it is older than the configured number of
// installed releases and nothing else pins it (active, last safe, an open
// quarantine, an attempt in flight or a recent replay baseline). The release
// row, its receipt and its control history stay; pruned_at records the prune.
//
// A pruned release is no longer a rollback or replay target. Rolling back to
// it would rebuild its index from Git, but retention has dropped its source
// links and claims, and the operator should choose a retained release or
// publish a revert commit through the normal gate instead.

// ErrReleasePruned refuses a replay that names a pruned release.
var ErrReleasePruned = fmt.Errorf("%w: release index was pruned by retention", ErrReplayTarget)

// prunedCode is the TargetError code for a pruned rollback target.
const prunedCode = "pruned"

// releasePrunedTx reports whether release id was pruned.
func releasePrunedTx(ctx context.Context, tx pgx.Tx, workspace, id string) (bool, error) {
	var pruned bool
	err := tx.QueryRow(ctx, `SELECT pruned_at IS NOT NULL FROM knowledge_releases WHERE workspace_id=$1 AND id::text=$2`, workspace, id).Scan(&pruned)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return pruned, err
}

// unprunePromotedTx clears pruned_at when a promotion installs the index of a
// release row that already existed (the same tree, policy and dataset). The
// rows are present again, so the release is a valid target again.
func unprunePromotedTx(ctx context.Context, tx pgx.Tx, workspace, id string) error {
	_, err := tx.Exec(ctx, `UPDATE knowledge_releases SET pruned_at=NULL WHERE workspace_id=$1 AND id=$2 AND pruned_at IS NOT NULL`, workspace, id)
	return err
}
