package investigation

import (
	"context"
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LiveAttempt is a dispatched attempt and when it was dispatched. The time
// identifies the dispatch: reconciliation changes the attempt only while it
// is unchanged.
type LiveAttempt struct {
	Input
	StartedAt time.Time
}

// LivePageSize is how many attempts one Live call returns.
const LivePageSize = 200

// Live lists, by attempt ID after the cursor, the attempts a workflow should
// be driving: running, in review or parked, and already dispatched. The
// policy version is the one each attempt is pinned to, which may be older
// than the store's. The worker compares them with Temporal to find attempts
// whose workflow closed without ending them.
func (s Store) Live(ctx context.Context, after string) ([]LiveAttempt, error) {
	var out []LiveAttempt
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT gap_id::text,id::text,base_release_id::text,policy_version,started_at FROM investigation_attempts
            WHERE workspace_id=$1 AND state IN ('running','review','parked') AND started_at IS NOT NULL AND base_release_id IS NOT NULL
            AND id>coalesce(NULLIF($2,'')::uuid,'00000000-0000-0000-0000-000000000000')
            ORDER BY id LIMIT $3`, s.Workspace, after, LivePageSize)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			a := LiveAttempt{WorkspaceID: s.Workspace}
			if err := rows.Scan(&a.GapID, &a.AttemptID, &a.BaseReleaseID, &a.PolicyVersion, &a.StartedAt); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, wrap("list live attempts", err)
}

// EndStranded ends running attempts that are not dispatched and are pinned
// to an older policy. Dispatch starts a running attempt only under the
// current policy, so these would hold a slot forever.
//
// A running attempt counts only once StrandedAfter has passed since it was
// promoted, so a rolling configuration change does not end an attempt that a
// replica still on the old policy has just promoted and is about to start.
// A queued attempt pinned to an older policy is never promoted either; it is
// cancelled (result policy-changed) and its gap is offered again by the
// drain under the current policy. Each attempt is re-checked under its row
// lock before it is ended.
func (s Store) EndStranded(ctx context.Context) error {
	return wrap("end stranded attempts", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		queued, err := tx.Query(ctx, `UPDATE investigation_attempts SET state='cancelled',result='policy-changed',ended_at=now()
            WHERE (workspace_id,id) IN (SELECT workspace_id,id FROM investigation_attempts
                WHERE workspace_id=$1 AND state='queued' AND policy_version<>$2 ORDER BY id LIMIT $3 FOR UPDATE SKIP LOCKED)
            RETURNING id::text`, s.Workspace, s.PolicyVersion, LivePageSize)
		if err != nil {
			return err
		}
		var cancelled []string
		for queued.Next() {
			var id string
			if err := queued.Scan(&id); err != nil {
				queued.Close()
				return err
			}
			cancelled = append(cancelled, id)
		}
		queued.Close()
		if err := queued.Err(); err != nil {
			return err
		}
		for _, id := range cancelled {
			if _, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: "attempt-cancelled",
				ObjectType: "attempt", ObjectID: id, Details: map[string]string{"reason": "policy-changed"}}); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT gap_id::text,id::text,base_release_id::text,policy_version FROM investigation_attempts
            WHERE workspace_id=$1 AND state='running' AND started_at IS NULL AND base_release_id IS NOT NULL AND policy_version<>$2
            AND coalesce(promoted_at,created_at) < now()-make_interval(secs=>$4)
            ORDER BY id LIMIT $3 FOR UPDATE SKIP LOCKED`, s.Workspace, s.PolicyVersion, LivePageSize, StrandedAfter.Seconds())
		if err != nil {
			return err
		}
		var stranded []Input
		for rows.Next() {
			in := Input{WorkspaceID: s.Workspace}
			if err := rows.Scan(&in.GapID, &in.AttemptID, &in.BaseReleaseID, &in.PolicyVersion); err != nil {
				rows.Close()
				return err
			}
			stranded = append(stranded, in)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, in := range stranded {
			// A configuration change, not the evidence, stranded it: the gap
			// returns to triaged and the drain offers it again.
			if err := s.endTx(ctx, tx, in, StateFailed, true); err != nil {
				return err
			}
		}
		return nil
	}))
}

// StrandedAfter is how long after its promotion an undispatched running
// attempt pinned to an older policy is left before it is ended.
const StrandedAfter = 10 * time.Minute

// DeclineRequested is the audit action that records a reviewer's rejection
// as soon as the review check sees it, before the forge is read. The proposal
// is marked rejected only once the forge shows it is not merged, so a merge
// still wins; until then this marker keeps the pull request from being armed
// or adopted, and an operator retry resumes the rejection.
const DeclineRequested = "proposal-decline-requested"

// lockDispatch locks a live attempt and reports whether it is still the
// dispatch the caller observed.
func (s Store) lockDispatch(ctx context.Context, tx pgx.Tx, a LiveAttempt) (bool, error) {
	var same bool
	err := tx.QueryRow(ctx, `SELECT coalesce(started_at=$3,false) AND state IN ('running','review','parked') FROM investigation_attempts
        WHERE (workspace_id,id)=($1,$2) FOR UPDATE`, s.Workspace, a.AttemptID, a.StartedAt).Scan(&same)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return same && err == nil, err
}

// EndDispatch ends an attempt whose workflow closed, like End, but only if it
// is still the dispatch the caller observed. An attempt retried or
// redispatched since then is left alone.
func (s Store) EndDispatch(ctx context.Context, a LiveAttempt, state string) error {
	if state != StateCancelled && state != StateFailed {
		return ErrMismatch
	}
	return wrap("end dispatched attempt", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		same, err := s.lockDispatch(ctx, tx, a)
		if err != nil || !same {
			return err
		}
		// A workflow that closed without recording its end was stopped by
		// infrastructure (a deterministic failure records its own end first),
		// so a failed one ends transient. Cancellation is an operator's.
		return s.endTx(ctx, tx, a.Input, state, state == StateFailed)
	}))
}

// Redispatch clears the dispatch of an attempt whose workflow Temporal does
// not know, so Dispatch starts it again. Its steps are idempotent in the
// operation ledger, and an attempt in review or parked restarts review-only.
func (s Store) Redispatch(ctx context.Context, a LiveAttempt) error {
	return wrap("redispatch attempt", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		same, err := s.lockDispatch(ctx, tx, a)
		if err != nil || !same {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET started_at=NULL WHERE (workspace_id,id)=($1,$2)`, s.Workspace, a.AttemptID); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: "attempt-redispatch", ObjectType: "attempt", ObjectID: a.AttemptID})
		return err
	}))
}

// RetryPendingPR is the operator's way out of a gap blocked by a pending
// pull request (an attempt that ended pending-pr-failed or
// pending-pr-cancelled). It reopens that attempt's open step: the old
// reservation is marked failed with error code operator-retry, which still
// counts as a possible pull request, and the attempt is queued for dispatch
// again. The open step evaluates the tree again and opens the pull request,
// or, when the base has moved, only adopts the one already on the branch.
// When a reviewer rejected the proposal (or requested that), the attempt
// instead returns to review under its pinned policy to finish the
// rejection, with no slot check. Nothing is sent from here. It returns ErrMismatch when
// the gap has no such attempt, ErrPolicyChanged when the attempt is pinned to
// an older policy, and ErrBusy when no slot is free.
func (s Store) RetryPendingPR(ctx context.Context, gap string) (Input, error) {
	var in Input
	if _, err := uuid.Parse(gap); err != nil {
		return in, ErrMismatch
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockQueue(ctx, tx); err != nil {
			return err
		}
		var canonical, id, base, policy string
		err := tx.QueryRow(ctx, `SELECT a.gap_id::text,a.id::text,a.base_release_id::text,a.policy_version FROM gap_reports r
            JOIN investigation_attempts a ON a.workspace_id=r.workspace_id AND a.gap_id=coalesce(r.canonical_gap_id,r.id)
            WHERE r.workspace_id=$1 AND r.id=$2 AND a.state IN ('failed','cancelled')
            AND a.result IN ('pending-pr-failed','pending-pr-cancelled') AND a.base_release_id IS NOT NULL
            ORDER BY a.created_at DESC,a.id DESC LIMIT 1 FOR UPDATE OF a`, s.Workspace, gap).Scan(&canonical, &id, &base, &policy)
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
		var declined bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM investigation_attempts a JOIN proposals p
            ON p.workspace_id=a.workspace_id AND p.id=a.proposal_id
            WHERE (a.workspace_id,a.id)=($1,$2) AND (p.approval_status='rejected' OR EXISTS(SELECT 1 FROM audit_events e
            WHERE e.workspace_id=p.workspace_id AND e.object_type='proposal' AND e.object_id=p.id::text AND e.action=$3)))`,
			s.Workspace, id, DeclineRequested).Scan(&declined); err != nil {
			return err
		}
		if declined {
			// A reviewer rejected the proposal (the rejection was recorded,
			// or only requested while the forge could not be read) and it
			// never completed. The retry resumes that path, review-only: the
			// check disarms auto-merge and completes the rejection. It never
			// reopens the open step and opens nothing, so it is allowed under
			// any policy, and it takes no running slot.
			if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='review',result='operator-retry',started_at=NULL,review_at=now()
                WHERE (workspace_id,id)=($1,$2)`, s.Workspace, id); err != nil {
				return err
			}
			// The review runs under the policy the attempt is pinned to.
			in = Input{WorkspaceID: s.Workspace, GapID: canonical, AttemptID: id, BaseReleaseID: base, PolicyVersion: policy}
			_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "operator", Action: "attempt-pr-retry", ObjectType: "attempt", ObjectID: id,
				Details: map[string]string{"resume": "declined"}})
			return err
		}
		if policy != s.PolicyVersion {
			// Reopening the open step could open a pull request from a
			// proposal the current configuration (allowed paths, sources)
			// never vetted. Only the pinned configuration may retry it.
			return ErrPolicyChanged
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
		if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='running',result='operator-retry',started_at=NULL,promoted_at=now()
            WHERE (workspace_id,id)=($1,$2)`, s.Workspace, id); err != nil {
			return err
		}
		in = s.input(canonical, id, base)
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "operator", Action: "attempt-pr-retry", ObjectType: "attempt", ObjectID: id})
		return err
	})
	return in, wrap("retry pending pull request", err)
}
