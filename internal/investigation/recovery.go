package investigation

import (
	"context"
	"errors"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Live lists the attempts a workflow should be driving: running, in review or
// parked, and already dispatched. The policy version is the one each attempt
// is pinned to, which may be older than the store's. The worker compares them
// with Temporal to find attempts whose workflow closed without ending them.
func (s Store) Live(ctx context.Context) ([]Input, error) {
	var out []Input
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT gap_id::text,id::text,base_release_id::text,policy_version FROM investigation_attempts
            WHERE workspace_id=$1 AND state IN ('running','review','parked') AND started_at IS NOT NULL AND base_release_id IS NOT NULL
            ORDER BY started_at,id LIMIT 200`, s.Workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			in := Input{WorkspaceID: s.Workspace}
			if err := rows.Scan(&in.GapID, &in.AttemptID, &in.BaseReleaseID, &in.PolicyVersion); err != nil {
				return err
			}
			out = append(out, in)
		}
		return rows.Err()
	})
	return out, err
}

// RetryPendingPR is the operator's way out of a gap blocked by a pending
// pull request (an attempt that ended pending-pr-failed or
// pending-pr-cancelled). It reopens that attempt's open step: the old
// reservation is marked failed and the attempt is queued for dispatch again.
// The open step then asks the forge for the attempt's deterministic branch
// and adopts the pull request it finds, after the forge-side check of the
// pinned parent and the full tree, or opens one if there is none. Nothing is
// sent from here. It returns ErrMismatch when the gap has no such attempt
// under the current policy, and ErrBusy when no slot is free.
func (s Store) RetryPendingPR(ctx context.Context, gap string) (Input, error) {
	var in Input
	if _, err := uuid.Parse(gap); err != nil {
		return in, ErrMismatch
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockQueue(ctx, tx); err != nil {
			return err
		}
		var canonical, id, base string
		err := tx.QueryRow(ctx, `SELECT a.gap_id::text,a.id::text,a.base_release_id::text FROM gap_reports r
            JOIN investigation_attempts a ON a.workspace_id=r.workspace_id AND a.gap_id=coalesce(r.canonical_gap_id,r.id)
            WHERE r.workspace_id=$1 AND r.id=$2 AND a.state IN ('failed','cancelled')
            AND a.result IN ('pending-pr-failed','pending-pr-cancelled') AND a.policy_version=$3 AND a.base_release_id IS NOT NULL
            ORDER BY a.created_at DESC,a.id DESC LIMIT 1 FOR UPDATE OF a`, s.Workspace, gap, s.PolicyVersion).Scan(&canonical, &id, &base)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrMismatch
		}
		if err != nil {
			return err
		}
		var live, prepared bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2
            AND state IN ('queued','running','review','parked')),
            EXISTS(SELECT 1 FROM operation_ledger WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$3,'prepare','step') AND status='completed')`,
			s.Workspace, canonical, id).Scan(&live, &prepared); err != nil {
			return err
		}
		if live || !prepared {
			return ErrTerminal
		}
		maxConcurrent := s.MaxConcurrent
		if maxConcurrent <= 0 {
			maxConcurrent = 4
		}
		var active int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND state='running'`, s.Workspace).Scan(&active); err != nil {
			return err
		}
		if active >= maxConcurrent {
			return ErrBusy
		}
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='failed',error_code='operator-retry',lease_until=NULL
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'pr','create')`, s.Workspace, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='pending',attempt_count=0,lease_until=NULL,error_code=''
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'open','step')`, s.Workspace, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='running',result='operator-retry',started_at=NULL
            WHERE (workspace_id,id)=($1,$2)`, s.Workspace, id); err != nil {
			return err
		}
		in = s.input(canonical, id, base)
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "operator", Action: "attempt-pr-retry", ObjectType: "attempt", ObjectID: id})
		return err
	})
	return in, err
}
