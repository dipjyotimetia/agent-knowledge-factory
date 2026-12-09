package investigation

import (
	"context"
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const leaseSeconds = 45

// MaxStepAttempts bounds how often one attempt step (prepare, open) may be
// leased. The investigation activity retry policy uses the same number, so a
// retried activity is never refused by the ledger before Temporal gives up.
const MaxStepAttempts = 8

// Lease is a worker's hold on one step of an attempt. Token fences writes:
// a worker whose lease was taken over cannot write. Done means the step
// already completed and nothing is held.
type Lease struct {
	Input
	Kind  string
	Token int64
	Done  bool
	// Revision is the operation key of a claim that is not a step (the
	// review clock of an escalation).
	Revision string `json:",omitempty"`
}

// Acquire leases the attempt's step for leaseSeconds. A step already
// completed returns a Done lease. It returns ErrBusy while another worker
// holds the step, ErrMismatch when the request digest differs from the first
// one, and ErrBudget after MaxStepAttempts leases.
func (s Store) Acquire(ctx context.Context, in Input, kind, digest string) (Lease, error) {
	lease := Lease{Input: in, Kind: kind}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		attempt, err := s.load(ctx, tx, in, true)
		if err != nil {
			return err
		}
		var status, previous string
		var active bool
		err = tx.QueryRow(ctx, `SELECT status,request_digest,lease_token,coalesce(lease_until>clock_timestamp(),false) FROM operation_ledger
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,$3,'step')`, s.Workspace, in.AttemptID, kind).
			Scan(&status, &previous, &lease.Token, &active)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if previous != "" && previous != digest {
			return ErrMismatch
		}
		if status == "completed" {
			lease.Done = true
			return nil
		}
		if attempt.State != StateRunning || status == "failed" {
			return ErrTerminal
		}
		if active {
			return ErrBusy
		}
		err = tx.QueryRow(ctx, `INSERT INTO operation_ledger(workspace_id,attempt_id,kind,operation_key,request_digest,status,attempt_count,lease_token,lease_until)
            VALUES($1,$2,$3,'step',$4,'pending',1,1,clock_timestamp()+make_interval(secs=>$5))
            ON CONFLICT(workspace_id,attempt_id,kind,operation_key) DO UPDATE SET
                lease_token=operation_ledger.lease_token+1,attempt_count=operation_ledger.attempt_count+1,
                lease_until=excluded.lease_until WHERE operation_ledger.attempt_count<$6 RETURNING lease_token`,
			s.Workspace, in.AttemptID, kind, digest, leaseSeconds, MaxStepAttempts).Scan(&lease.Token)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBudget
		}
		return err
	})
	return lease, wrap("acquire investigation lease", err)
}

// Fence returns a context whose transactions first check that the lease is
// still held and the attempt still running, and fail with ErrStale if not.
func (s Store) Fence(ctx context.Context, lease Lease) context.Context {
	return postgres.WithTransactionFence(ctx, func(ctx context.Context, tx pgx.Tx, workspace string) error {
		if workspace != s.Workspace || lease.WorkspaceID != s.Workspace {
			return ErrMismatch
		}
		attempt, err := s.load(ctx, tx, lease.Input, true)
		if err != nil {
			return err
		}
		if attempt.State != StateRunning {
			return ErrStale
		}
		var token int64
		err = tx.QueryRow(ctx, `SELECT lease_token FROM operation_ledger WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,$3,'step')
            AND status='pending' AND lease_token=$4 AND lease_until>clock_timestamp() FOR UPDATE`,
			s.Workspace, lease.AttemptID, lease.Kind, lease.Token).Scan(&token)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStale
		}
		return err
	})
}

// Renew extends a held lease by leaseSeconds.
func (s Store) Renew(ctx context.Context, lease Lease) error {
	return wrap("renew investigation lease", s.DB.WithWorkspace(s.Fence(ctx, lease), s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE operation_ledger SET lease_until=clock_timestamp()+make_interval(secs=>$5)
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,$3,'step') AND lease_token=$4`,
			s.Workspace, lease.AttemptID, lease.Kind, lease.Token, leaseSeconds)
		return err
	}))
}

// Release gives up a held lease after a failed step and records the error
// code. A terminal failure marks the step failed; otherwise it can be leased
// again.
func (s Store) Release(ctx context.Context, lease Lease, code string, terminal bool) error {
	return wrap("release investigation lease", s.DB.WithWorkspace(s.Fence(ctx, lease), s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE operation_ledger SET lease_until=NULL,error_code=$5,status=CASE WHEN $6 THEN 'failed' ELSE 'pending' END
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,$3,'step') AND lease_token=$4`,
			s.Workspace, lease.AttemptID, lease.Kind, lease.Token, code, terminal)
		return err
	}))
}

// Finish completes the leased step and moves the attempt to state with the
// given result and proposal. Leaving running is audited.
func (s Store) Finish(ctx context.Context, lease Lease, state, result, proposal string) error {
	return wrap("finish investigation step", s.DB.WithWorkspace(s.Fence(ctx, lease), s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='completed',lease_until=NULL,error_code=''
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,$3,'step') AND lease_token=$4`,
			s.Workspace, lease.AttemptID, lease.Kind, lease.Token); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state=$3,result=$4,proposal_id=coalesce(NULLIF($5,'')::uuid,proposal_id),
            review_at=CASE WHEN $3='review' THEN now() ELSE review_at END,
            ended_at=CASE WHEN $3 IN ('completed','failed','cancelled') THEN now() ELSE ended_at END WHERE (workspace_id,id)=($1,$2)`,
			s.Workspace, lease.AttemptID, state, result, proposal)
		if err != nil || state == StateRunning {
			return err
		}
		if result == ResultNoProposal || result == ResultTransient {
			if err := s.releaseFeedback(ctx, tx, lease.AttemptID); err != nil {
				return err
			}
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: "attempt-" + state,
			ObjectType: "attempt", ObjectID: lease.AttemptID, Details: map[string]string{"reason": result}})
		return err
	}))
}

// PriorPR reports whether a pull request was already reserved for the
// attempt. A reservation for another request or branch is ErrMismatch.
func (s Store) PriorPR(ctx context.Context, in Input, digest, branch string) (bool, error) {
	var previous, ref string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		// A reservation marked failed is known to have no pull request of its
		// own (see RetryPendingPR), so it does not pin the request.
		err := tx.QueryRow(ctx, `SELECT request_digest,external_ref FROM operation_ledger
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'pr','create') AND status<>'failed'`, s.Workspace, in.AttemptID).Scan(&previous, &ref)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return false, fmt.Errorf("read prior pull request reservation: %w", err)
	}
	if previous != "" && (previous != digest || ref != branch) {
		return false, ErrMismatch
	}
	return previous != "", nil
}

// ReservePR records the pull request request digest and branch before the
// create call, with the evaluation receipt. Only a new or failed reservation
// can be taken; anything else is ErrMismatch.
func (s Store) ReservePR(ctx context.Context, in Input, digest, branch, receipt string) error {
	return wrap("reserve pull request", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO operation_ledger(workspace_id,attempt_id,kind,operation_key,request_digest,status,external_ref,attempt_count)
            VALUES($1,$2,'pr','create',$3,'pending',$4,1)
            ON CONFLICT(workspace_id,attempt_id,kind,operation_key) DO UPDATE SET request_digest=excluded.request_digest,
                status='pending',external_ref=excluded.external_ref,error_code='',attempt_count=operation_ledger.attempt_count+1
            WHERE operation_ledger.status='failed'`, s.Workspace, in.AttemptID, digest, branch)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrMismatch
		}
		_, err = tx.Exec(ctx, `UPDATE investigation_attempts SET evaluation_receipt_id=$3 WHERE (workspace_id,id)=($1,$2)`,
			s.Workspace, in.AttemptID, receipt)
		return err
	}))
}

// RetriedPR reports whether the attempt's reservation was reopened by an
// operator retry (RetryPendingPR). Such a request may already have a pull
// request, so only the forge can say whether a moved base matters.
func (s Store) RetriedPR(ctx context.Context, in Input) (bool, error) {
	var retried bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operation_ledger WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'pr','create')
            AND status='failed' AND error_code='operator-retry')`, s.Workspace, in.AttemptID).Scan(&retried)
	})
	return retried, wrap("read pull request retry", err)
}

// CompletePR marks the attempt's pull request reservation completed.
func (s Store) CompletePR(ctx context.Context, in Input) error {
	return wrap("complete pull request reservation", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='completed' WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'pr','create')`,
			s.Workspace, in.AttemptID)
		return err
	}))
}

// RequeueStaleBase closes a step that is known to have created no PR and waits
// for a new release before starting another investigation of the same gap.
func (s Store) RequeueStaleBase(ctx context.Context, lease Lease) error {
	return wrap("requeue stale base", s.DB.WithWorkspace(s.Fence(ctx, lease), s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='failed',error_code='stale-base'
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'pr','create')`, s.Workspace, lease.AttemptID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='completed',lease_until=NULL,error_code='stale-base'
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'open','step')`, s.Workspace, lease.AttemptID); err != nil {
			return err
		}
		if err := s.endStaleBase(ctx, tx, lease, "open"); err != nil {
			return err
		}
		if err := s.restartPreparation(ctx, tx, lease.GapID); err != nil {
			return err
		}
		if err := s.releaseFeedback(ctx, tx, lease.AttemptID); err != nil {
			return err
		}
		// The replaced proposal keeps its history. Its feedback is released, not
		// consumed, and the new attempt may select it again.
		if _, err := (feedback.Store{DB: s.DB}).DisposeTx(ctx, tx, s.Workspace, lease.AttemptID, feedback.DispositionSuperseded); err != nil {
			return err
		}
		return s.queueAfterRelease(ctx, tx, lease)
	}))
}

// DeferStaleBase ends an attempt whose pinned release is no longer the head
// of the default branch, before its curator runs: the proposal could never be
// opened (the pull request base check would refuse it), so no model budget or
// evidence fetch is spent on it. The prepare step is closed, the attempt ends
// failed with result stale-base and an audit record, and a new attempt waits,
// queued, for a release newer than this one. The gap is left as it is.
func (s Store) DeferStaleBase(ctx context.Context, lease Lease) error {
	return wrap("defer stale base", s.DB.WithWorkspace(s.Fence(ctx, lease), s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='completed',lease_until=NULL,error_code='stale-base'
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,$3,'step')`, s.Workspace, lease.AttemptID, lease.Kind); err != nil {
			return err
		}
		if err := s.endStaleBase(ctx, tx, lease, lease.Kind); err != nil {
			return err
		}
		if err := s.releaseFeedback(ctx, tx, lease.AttemptID); err != nil {
			return err
		}
		return s.queueAfterRelease(ctx, tx, lease)
	}))
}

// endStaleBase ends the leased attempt failed with result stale-base, sets
// ended_at and audits it, like every other end.
func (s Store) endStaleBase(ctx context.Context, tx pgx.Tx, lease Lease, step string) error {
	if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='failed',result='stale-base',ended_at=now()
        WHERE (workspace_id,id)=($1,$2)`, s.Workspace, lease.AttemptID); err != nil {
		return err
	}
	_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: "attempt-failed",
		ObjectType: "attempt", ObjectID: lease.AttemptID, Details: map[string]string{"reason": "stale-base", "step": step}})
	return err
}

// queueAfterRelease queues a new attempt of the gap that Starts promotes only
// once a release other than the stale one is active.
func (s Store) queueAfterRelease(ctx context.Context, tx pgx.Tx, lease Lease) error {
	_, err := tx.Exec(ctx, `INSERT INTO investigation_attempts(workspace_id,id,gap_id,base_release_id,policy_version,state)
      VALUES($1,$2,$3,$4,$5,'queued')`, s.Workspace, uuid.NewString(), lease.GapID, lease.BaseReleaseID, lease.PolicyVersion)
	return err
}

func (s Store) restartPreparation(ctx context.Context, tx pgx.Tx, gap string) error {
	tag, err := tx.Exec(ctx, `UPDATE gap_reports SET state='investigating',updated_at=now()
      WHERE workspace_id=$1 AND id=$2 AND state='proposal-ready'`, s.Workspace, gap)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrMismatch
	}
	return nil
}

// ErrDone means a once-only operation was already completed.
var ErrDone = errors.New("investigation operation already completed")

// escalationLease outlasts the escalation activity's start-to-close timeout,
// so a claim cannot expire under an execution that is still allowed to run.
const escalationLease = 4 * 60

// ClaimEscalation claims the review escalation of one review clock (revision)
// before any forge call. It returns ErrDone when that escalation was
// completed and ErrBusy while another execution holds the claim. An expired
// claim (a dead worker) is taken over with a new token.
func (s Store) ClaimEscalation(ctx context.Context, in Input, revision string) (Lease, error) {
	lease := Lease{Input: in, Kind: "escalation"}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.loadPinned(ctx, tx, in, true); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `INSERT INTO operation_ledger(workspace_id,attempt_id,kind,operation_key,request_digest,status,attempt_count,lease_token,lease_until)
            VALUES($1,$2,'escalation',$3,$3,'pending',1,1,clock_timestamp()+make_interval(secs=>$4))
            ON CONFLICT(workspace_id,attempt_id,kind,operation_key) DO UPDATE SET
                lease_token=operation_ledger.lease_token+1,attempt_count=operation_ledger.attempt_count+1,lease_until=excluded.lease_until
            WHERE operation_ledger.status='pending' AND coalesce(operation_ledger.lease_until<=clock_timestamp(),true)
            RETURNING lease_token`, s.Workspace, in.AttemptID, revision, escalationLease).Scan(&lease.Token)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM operation_ledger WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'escalation',$3)`,
			s.Workspace, in.AttemptID, revision).Scan(&status); err != nil {
			return err
		}
		if status == "completed" {
			return ErrDone
		}
		return ErrBusy
	})
	lease.Revision = revision
	return lease, wrap("claim review escalation", err)
}

// CompleteEscalation marks a claimed escalation completed and runs record in
// the same transaction. A claim taken over by another execution is ErrStale,
// and record does not run.
func (s Store) CompleteEscalation(ctx context.Context, lease Lease, record func(context.Context, pgx.Tx) error) error {
	return wrap("complete review escalation", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE operation_ledger SET status='completed',lease_until=NULL
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'escalation',$3) AND lease_token=$4 AND status='pending'`,
			s.Workspace, lease.AttemptID, lease.Revision, lease.Token)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrStale
		}
		if record == nil {
			return nil
		}
		return record(ctx, tx)
	}))
}

// ReleaseEscalation gives up a held escalation claim that was not completed,
// so a retry of the same execution can claim it again at once instead of
// waiting for the lease to expire. A claim that was taken over or completed
// is left alone.
func (s Store) ReleaseEscalation(ctx context.Context, lease Lease) error {
	return wrap("release review escalation", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE operation_ledger SET lease_until=NULL
            WHERE (workspace_id,attempt_id,kind,operation_key)=($1,$2,'escalation',$3) AND lease_token=$4 AND status='pending'`,
			s.Workspace, lease.AttemptID, lease.Revision, lease.Token)
		return err
	}))
}
