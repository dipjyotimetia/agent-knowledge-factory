// Package investigation owns the durable investigation queue and operation leases.
package investigation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	// ErrMismatch means the input names another workspace, policy version or
	// attempt than the one stored, or a request does not match its record.
	ErrMismatch = errors.New("investigation workspace, policy or attempt mismatch")
	// ErrBusy means another worker holds the step's lease or no slot is free.
	ErrBusy = errors.New("investigation lease is already held")
	// ErrStale means the caller's lease expired or the attempt left running.
	ErrStale = errors.New("investigation lease expired")
	// ErrTerminal means the attempt or gap can no longer move forward.
	ErrTerminal = errors.New("investigation is terminal")
	// ErrBudget means a step was leased MaxStepAttempts times.
	ErrBudget = errors.New("investigation operation exhausted its budget")
	// ErrPolicyChanged means the attempt is pinned to an older curation
	// policy. Its open step may run only under the configuration it was
	// prepared with.
	ErrPolicyChanged = errors.New("investigation attempt is pinned to an older curation policy; restore that configuration to retry it")
)

// Attempt states, as stored in investigation_attempts.state. A queued
// attempt waits for a slot; running, review and parked attempts are live;
// completed, failed and cancelled attempts have ended.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateReview    = "review"
	StateParked    = "parked"
	StateCompleted = "completed"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// Input identifies one investigation attempt: the workspace, the canonical
// gap, the attempt, the release it is based on and the policy version it is
// pinned to. Every store operation checks it against the stored attempt.
type Input struct {
	WorkspaceID   string
	GapID         string
	AttemptID     string
	BaseReleaseID string
	PolicyVersion string
}

// Store is the PostgreSQL investigation queue and operation ledger of one
// workspace. MaxConcurrent bounds running attempts (default 4).
type Store struct {
	DB            *postgres.DB
	Workspace     string
	PolicyVersion string
	MaxConcurrent int
}

// Attempt is a stored attempt: its input, state, proposal and result.
type Attempt struct {
	Input
	State, ProposalID, Result string
}

// wrap adds the operation name to a non-nil error. errors.Is and errors.As
// still reach the cause, so callers keep matching the sentinels above.
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", op, err)
}

func (s Store) input(gap, id, base string) Input {
	return Input{WorkspaceID: s.Workspace, GapID: gap, AttemptID: id, BaseReleaseID: base, PolicyVersion: s.PolicyVersion}
}

// Enqueue returns the live attempt of the gap's canonical gap, or queues a
// new one. It returns ErrTerminal when the gap is closed or blocked by a
// pending pull request.
func (s Store) Enqueue(ctx context.Context, gap string) (Input, error) {
	var result Input
	if _, err := uuid.Parse(gap); err != nil {
		return result, ErrMismatch
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockQueue(ctx, tx); err != nil {
			return err
		}
		var canonical, state string
		err := tx.QueryRow(ctx, `SELECT g.id::text,g.state FROM gap_reports r JOIN gap_reports g
            ON (g.workspace_id,g.id)=(r.workspace_id,coalesce(r.canonical_gap_id,r.id))
            WHERE r.workspace_id=$1 AND r.id=$2 FOR UPDATE OF g`, s.Workspace, gap).Scan(&canonical, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrMismatch
		}
		if err != nil {
			return err
		}
		var id, base, policyVersion string
		err = tx.QueryRow(ctx, `SELECT id::text,coalesce(base_release_id::text,''),policy_version
            FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2 AND state IN ('queued','running','review','parked')`,
			s.Workspace, canonical).Scan(&id, &base, &policyVersion)
		if err == nil {
			result = Input{WorkspaceID: s.Workspace, GapID: canonical, AttemptID: id, BaseReleaseID: base, PolicyVersion: policyVersion}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM investigation_attempts WHERE workspace_id=$1 AND gap_id=$2
            AND result IN ('pending-pr-failed','pending-pr-cancelled'))`, s.Workspace, canonical).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return ErrTerminal
		}
		switch state {
		case "new", "triaged", "investigating":
		default:
			return ErrTerminal
		}
		id = uuid.NewString()
		result = s.input(canonical, id, "")
		_, err = tx.Exec(ctx, `INSERT INTO investigation_attempts(workspace_id,id,gap_id,policy_version,state)
            VALUES($1,$2,$3,$4,'queued')`, s.Workspace, id, canonical, s.PolicyVersion)
		return err
	})
	return result, wrap("enqueue investigation", err)
}

func (s Store) lockQueue(ctx context.Context, tx pgx.Tx) error {
	var ws string
	return tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id=$1 FOR UPDATE`, s.Workspace).Scan(&ws)
}

// Starts promotes queued attempts into free running slots, unless
// publication is held, and returns up to 100 live attempts not yet
// dispatched.
func (s Store) Starts(ctx context.Context) ([]Input, error) {
	var inputs []Input
	maxConcurrent := s.MaxConcurrent
	if maxConcurrent <= 0 {
		maxConcurrent = 4
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var base string
		var held bool
		if err := tx.QueryRow(ctx, `SELECT coalesce(active_release_id::text,''),publication_hold
            FROM workspaces WHERE id=$1 FOR UPDATE`, s.Workspace).Scan(&base, &held); err != nil {
			return err
		}
		tripped := false
		if !held && base != "" {
			// After BreakerFailures attempts in a row ended by infrastructure
			// within BreakerWindow, no queued attempt is promoted: each would
			// spend its evidence fetch and its model budget on the same
			// outage. The breaker closes on its own once the window passes.
			if err := tx.QueryRow(ctx, `SELECT count(*)=$3 AND count(*) FILTER (WHERE state='failed' AND result=$4)=$3 FROM (
                SELECT state,result FROM investigation_attempts WHERE workspace_id=$1 AND ended_at > now()-make_interval(secs=>$2)
                ORDER BY ended_at DESC, id DESC LIMIT $3) recent`, s.Workspace, BreakerWindow.Seconds(), BreakerFailures, ResultFailedTransient).Scan(&tripped); err != nil {
				return err
			}
		}
		if !held && base != "" && !tripped {
			var active int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM investigation_attempts WHERE workspace_id=$1 AND state='running'`, s.Workspace).Scan(&active); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state='running',base_release_id=$2,promoted_at=now(),
                target_case_ids=ARRAY(SELECT c.case_id FROM gap_retrieval_cases c WHERE
                    (c.workspace_id,c.gap_id)=(investigation_attempts.workspace_id,investigation_attempts.gap_id) ORDER BY c.case_id) WHERE (workspace_id,id) IN (
                SELECT workspace_id,id FROM investigation_attempts WHERE workspace_id=$1 AND state='queued'
                AND policy_version=$3 AND base_release_id IS DISTINCT FROM $2::uuid ORDER BY created_at,id LIMIT $4)`, s.Workspace, base, s.PolicyVersion, max(0, maxConcurrent-active)); err != nil {
				return err
			}
		}
		// A running attempt is dispatched only under the current policy. An
		// attempt in review or parked only watches its pull request, so it is
		// dispatched under the version it was pinned to.
		rows, err := tx.Query(ctx, `SELECT gap_id::text,id::text,base_release_id::text,policy_version FROM investigation_attempts
            WHERE workspace_id=$1 AND started_at IS NULL AND base_release_id IS NOT NULL
            AND (state IN ('review','parked') OR (state='running' AND policy_version=$2))
            ORDER BY created_at,id LIMIT 100`, s.Workspace, s.PolicyVersion)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			in := Input{WorkspaceID: s.Workspace}
			if err := rows.Scan(&in.GapID, &in.AttemptID, &in.BaseReleaseID, &in.PolicyVersion); err != nil {
				return err
			}
			inputs = append(inputs, in)
		}
		return rows.Err()
	})
	return inputs, wrap("list investigation starts", err)
}

// Started records that the attempt's workflow was dispatched.
func (s Store) Started(ctx context.Context, in Input) error {
	return wrap("mark investigation started", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.loadPinned(ctx, tx, in, false); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET started_at=coalesce(started_at,now()) WHERE workspace_id=$1 AND id=$2`, s.Workspace, in.AttemptID)
		return err
	}))
}

func (s Store) load(ctx context.Context, tx pgx.Tx, in Input, lock bool) (Attempt, error) {
	if in.PolicyVersion != s.PolicyVersion {
		return Attempt{Input: in}, ErrMismatch
	}
	return s.loadPinned(ctx, tx, in, lock)
}

// loadPinned loads the attempt under the policy version it was pinned to,
// which may be older than the store's. Only operations that end or watch an
// attempt use it; every curation step uses load, which requires the current
// policy.
func (s Store) loadPinned(ctx context.Context, tx pgx.Tx, in Input, lock bool) (Attempt, error) {
	out := Attempt{Input: in}
	if in.WorkspaceID != s.Workspace || in.PolicyVersion == "" {
		return out, ErrMismatch
	}
	for _, id := range []string{in.GapID, in.AttemptID, in.BaseReleaseID} {
		if _, err := uuid.Parse(id); err != nil {
			return out, ErrMismatch
		}
	}
	query := `SELECT state,coalesce(proposal_id::text,''),result FROM investigation_attempts
        WHERE workspace_id=$1 AND id=$2 AND gap_id=$3 AND base_release_id=$4 AND policy_version=$5`
	if lock {
		query += " FOR UPDATE"
	}
	err := tx.QueryRow(ctx, query, s.Workspace, in.AttemptID, in.GapID, in.BaseReleaseID, in.PolicyVersion).Scan(&out.State, &out.ProposalID, &out.Result)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrMismatch
	}
	return out, err
}

// Get reads the attempt under its pinned policy version. It changes nothing;
// operations that curate check the current policy themselves.
func (s Store) Get(ctx context.Context, in Input) (Attempt, error) {
	var out Attempt
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.loadPinned(ctx, tx, in, false)
		return err
	})
	return out, wrap("get investigation attempt", err)
}

// Page returns up to 50 gap IDs after the cursor that the drain may enqueue.
func (s Store) Page(ctx context.Context, after string) ([]string, error) {
	var out []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		// A gap with no attempt is offered. So is a gap that is open again
		// (triaged) because its last attempt was cut short by infrastructure
		// (ResultTransient: provider outage or rate limit, wall time;
		// ResultFailedTransient: a step stopped by a database, forge or
		// source failure): no
		// attempt is live, the last one ended at least MinRetryDelay ago, and
		// the gap has had fewer than MaxAutoAttempts attempts. A deterministic
		// stop (budget, provider refusal) waits for an operator. A gap whose
		// queued attempt was cancelled because the policy changed is offered
		// again under the current policy.
		rows, err := tx.Query(ctx, `SELECT id::text FROM gap_reports g WHERE workspace_id=$1 AND id>coalesce(NULLIF($2,'')::uuid,'00000000-0000-0000-0000-000000000000')
            AND canonical_gap_id IS NULL AND state IN ('new','triaged','investigating')
            AND (NOT EXISTS (SELECT 1 FROM investigation_attempts a WHERE a.workspace_id=g.workspace_id AND a.gap_id=g.id)
              OR (SELECT a.state='cancelled' AND a.result='policy-changed'
                     FROM investigation_attempts a WHERE a.workspace_id=g.workspace_id AND a.gap_id=g.id
                     ORDER BY a.created_at DESC, a.id DESC LIMIT 1)
              OR (g.state='triaged'
                AND (SELECT count(*) FROM investigation_attempts a WHERE a.workspace_id=g.workspace_id AND a.gap_id=g.id) < $3
                AND (SELECT ((a.state='completed' AND a.result=$5) OR (a.state='failed' AND a.result=$6))
                       AND coalesce(a.ended_at,a.created_at) < now()-make_interval(secs=>$4)
                     FROM investigation_attempts a WHERE a.workspace_id=g.workspace_id AND a.gap_id=g.id
                     ORDER BY a.created_at DESC, a.id DESC LIMIT 1)))
            ORDER BY id LIMIT 50`, s.Workspace, after, MaxAutoAttempts, MinRetryDelay.Seconds(), ResultTransient, ResultFailedTransient)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	return out, wrap("page investigable gaps", err)
}

// The queue's circuit breaker: BreakerFailures consecutive attempts ended by
// infrastructure within BreakerWindow stop promotion until the window passes.
const (
	BreakerFailures = 3
	BreakerWindow   = 15 * time.Minute
)

// Automatic re-investigation of a transient abstention is bounded: a gap gets
// at most MaxAutoAttempts attempts from the drain, at least MinRetryDelay
// apart. An operator can still enqueue one with kfactory curate start.
const (
	MaxAutoAttempts = 3
	MinRetryDelay   = time.Hour
)

// Results of an attempt that ended without a proposal. ResultTransient marks
// a completed attempt that the provider or the wall time cut short;
// ResultFailedTransient marks a failed attempt whose step infrastructure
// stopped (see EndTransient). The drain retries both.
const (
	ResultNoProposal      = "no-proposal"
	ResultTransient       = "no-proposal-transient"
	ResultFailedTransient = "activity-failed-transient"
)

// BaseSHA returns the Git commit of the release the attempt is based on.
func (s Store) BaseSHA(ctx context.Context, in Input) (string, error) {
	var sha string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		// Read-only, and used to rebuild the pinned corpus when a merge of an
		// older attempt's pull request is captured. Curation steps are still
		// gated on the current policy when their lease is acquired.
		if _, err := s.loadPinned(ctx, tx, in, false); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT git_sha FROM knowledge_releases WHERE workspace_id=$1 AND id=$2`, s.Workspace, in.BaseReleaseID).Scan(&sha)
	})
	return sha, wrap("read attempt base sha", err)
}

// Transition moves the attempt from one state to another and audits it. It
// is a no-op when the attempt is already in the target state and returns
// ErrTerminal when it is in neither.
func (s Store) Transition(ctx context.Context, in Input, from, to, reason string) error {
	return wrap("transition investigation attempt", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		attempt, err := s.loadPinned(ctx, tx, in, true)
		if err != nil {
			return err
		}
		if attempt.State == to {
			return nil
		}
		if attempt.State != from {
			return ErrTerminal
		}
		if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state=$3,result=$4 WHERE (workspace_id,id)=($1,$2)`, s.Workspace, in.AttemptID, to, reason); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: "attempt-" + to,
			ObjectType: "attempt", ObjectID: in.AttemptID, Details: map[string]string{"reason": reason}})
		return err
	}))
}

// Review returns the attempt of the gap that is in review or parked.
func (s Store) Review(ctx context.Context, gap string) (Input, error) {
	var in Input
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		// The attempt keeps the policy version it was pinned to.
		var id, base, policy string
		err := tx.QueryRow(ctx, `SELECT id::text,base_release_id::text,policy_version FROM investigation_attempts WHERE workspace_id=$1
            AND gap_id::text=$2 AND state IN ('review','parked')`, s.Workspace, gap).Scan(&id, &base, &policy)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrMismatch
		}
		if err != nil {
			return err
		}
		in = Input{WorkspaceID: s.Workspace, GapID: gap, AttemptID: id, BaseReleaseID: base, PolicyVersion: policy}
		return nil
	})
	return in, wrap("find attempt in review", err)
}

// Decline is a reviewer's rejection as the API received it. Actor and Role
// come from the authenticated principal; Reason is bounded and screened by
// the caller and is never shown to a model.
type Decline struct {
	Actor, Role, Reason, RequestID string
}

// RecordDecline persists a reviewer's rejection of the gap's proposal in one
// transaction: the audit log records DeclineRequested with the real actor,
// role and reason, once per proposal. From then on the proposal is never
// armed, adopted or opened again, and the attempt's next review check (or an
// operator retry of a pending pull request) completes the rejection without
// any workflow signal. It returns the attempt and whether its workflow is live
// and should be woken. A gap with no proposal to decide is ErrNoReview, and a
// merged proposal is ErrReviewClosed.
func (s Store) RecordDecline(ctx context.Context, gap string, d Decline) (Input, bool, error) {
	var in Input
	var live bool
	if _, err := uuid.Parse(gap); err != nil {
		return in, false, domain.ErrNoReview
	}
	if d.Actor == "" {
		return in, false, ErrMismatch
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		// The attempt in review or parked, or one that ended with its pull
		// request pending: that pull request is still open and may be armed.
		var id, base, policy, state, proposal string
		err := tx.QueryRow(ctx, `SELECT id::text,base_release_id::text,policy_version,state,proposal_id::text FROM investigation_attempts
            WHERE workspace_id=$1 AND gap_id=$2 AND proposal_id IS NOT NULL AND base_release_id IS NOT NULL
              AND (state IN ('review','parked') OR result IN ('pending-pr-failed','pending-pr-cancelled'))
            ORDER BY (state IN ('review','parked')) DESC, created_at DESC, id DESC LIMIT 1 FOR UPDATE`, s.Workspace, gap).
			Scan(&id, &base, &policy, &state, &proposal)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNoReview
		}
		if err != nil {
			return err
		}
		in, live = Input{WorkspaceID: s.Workspace, GapID: gap, AttemptID: id, BaseReleaseID: base, PolicyVersion: policy}, state == StateReview || state == StateParked
		var approval string
		if err := tx.QueryRow(ctx, `SELECT approval_status FROM proposals WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, s.Workspace, proposal).Scan(&approval); err != nil {
			return err
		}
		if approval == "merged" {
			return domain.ErrReviewClosed
		}
		var seen bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM audit_events WHERE workspace_id=$1 AND object_type='proposal' AND object_id=$2 AND action=$3)`,
			s.Workspace, proposal, DeclineRequested).Scan(&seen); err != nil || seen {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: d.Actor, Action: DeclineRequested, ObjectType: "proposal", ObjectID: proposal,
			RequestID: d.RequestID, Details: map[string]string{"role": d.Role, "reason": d.Reason, "gap_id": gap, "attempt_id": id}})
		return err
	})
	return in, live, wrap("record review decline", err)
}

// DeclineActor returns who requested the proposal's rejection, as recorded by
// RecordDecline, or "reviewer" when the pull request was closed on the forge
// and no request was recorded.
func DeclineActor(ctx context.Context, tx pgx.Tx, workspace, proposal string) (string, error) {
	var actor string
	err := tx.QueryRow(ctx, `SELECT actor FROM audit_events WHERE workspace_id=$1 AND object_type='proposal' AND object_id=$2 AND action=$3
        ORDER BY created_at, id LIMIT 1`, workspace, proposal, DeclineRequested).Scan(&actor)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && actor == "") {
		return "reviewer", nil
	}
	return actor, err
}

// Resume returns a parked attempt to review, with a fresh review clock, when
// a running slot is free. An attempt already in review is returned as is.
func (s Store) Resume(ctx context.Context, id string) (Input, error) {
	var in Input
	if _, err := uuid.Parse(id); err != nil {
		return in, ErrMismatch
	}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockQueue(ctx, tx); err != nil {
			return err
		}
		// Resuming only watches the pull request again, so an attempt pinned
		// to an older policy can be resumed under its own version.
		var gap, base, state, policy string
		err := tx.QueryRow(ctx, `SELECT gap_id::text,base_release_id::text,state,policy_version FROM investigation_attempts WHERE (workspace_id,id)=($1,$2)
            AND state IN ('parked','review') AND base_release_id IS NOT NULL FOR UPDATE`, s.Workspace, id).Scan(&gap, &base, &state, &policy)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrMismatch
		}
		if err != nil {
			return err
		}
		in = Input{WorkspaceID: s.Workspace, GapID: gap, AttemptID: id, BaseReleaseID: base, PolicyVersion: policy}
		if state == StateReview {
			return nil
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
		_, err = tx.Exec(ctx, `UPDATE investigation_attempts SET state='review',review_at=now(),reminded_at=NULL,result=''
            WHERE (workspace_id,id)=($1,$2)`, s.Workspace, id)
		if err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "operator", Action: "attempt-resumed", ObjectType: "attempt", ObjectID: id})
		return err
	})
	return in, wrap("resume investigation attempt", err)
}

// Remind records, once, that a review reminder was sent for the attempt.
func (s Store) Remind(ctx context.Context, in Input) error {
	return wrap("record review reminder", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		attempt, err := s.loadPinned(ctx, tx, in, true)
		if err != nil {
			return err
		}
		if attempt.State != StateReview {
			return nil
		}
		tag, err := tx.Exec(ctx, `UPDATE investigation_attempts SET reminded_at=now() WHERE (workspace_id,id)=($1,$2) AND reminded_at IS NULL`, s.Workspace, in.AttemptID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: "review-reminder", ObjectType: "attempt", ObjectID: in.AttemptID})
		return err
	}))
}

// WorkflowID is the Temporal workflow ID of the attempt.
func WorkflowID(in Input) string {
	return fmt.Sprintf("curate-%s-%s-%s", in.WorkspaceID, in.GapID, in.AttemptID)
}

// ReviewClock is the review state of an attempt: when review started,
// whether a reminder was sent and the proposal under review.
type ReviewClock struct {
	State      string
	At         time.Time
	Reminded   bool
	ProposalID string
}

// ReviewClock reads the attempt's review clock. At and Reminded are set only
// for an attempt in review or parked.
func (s Store) ReviewClock(ctx context.Context, in Input) (ReviewClock, error) {
	var result ReviewClock
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		attempt, err := s.loadPinned(ctx, tx, in, false)
		if err != nil {
			return err
		}
		result.State, result.ProposalID = attempt.State, attempt.ProposalID
		if attempt.State != StateReview && attempt.State != StateParked {
			return nil
		}
		return tx.QueryRow(ctx, `SELECT review_at,reminded_at IS NOT NULL FROM investigation_attempts
            WHERE (workspace_id,id)=($1,$2)`, s.Workspace, in.AttemptID).Scan(&result.At, &result.Reminded)
	})
	return result, wrap("read review clock", err)
}

// End records cancellation or a deterministic failure while preserving a
// pending PR. A gap with no pull request moves to the same terminal state.
func (s Store) End(ctx context.Context, in Input, state string) error {
	if state != StateCancelled && state != StateFailed {
		return ErrMismatch
	}
	return wrap("end investigation attempt", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return s.endTx(ctx, tx, in, state, false)
	}))
}

// EndTransient records an attempt that infrastructure stopped: a database,
// forge, source or provider failure that outlasted the step's retries, a
// timeout, or a workflow that closed without recording an end. The attempt
// ends failed with ResultFailedTransient. A gap with no pull request is not
// failed: it returns to triaged, so the drain's bounded retry offers it again
// (see Page). A pending pull request is preserved exactly as End does.
func (s Store) EndTransient(ctx context.Context, in Input) error {
	return wrap("end investigation attempt", s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return s.endTx(ctx, tx, in, StateFailed, true)
	}))
}

// requeueable are the gap states an infrastructure failure returns to
// triaged. Every later state has a pull request or a decision of its own.
var requeueable = map[string]bool{
	domain.StateNew: true, domain.StateTriaged: true, domain.StateInvestigating: true, domain.StateProposalReady: true,
}

func (s Store) endTx(ctx context.Context, tx pgx.Tx, in Input, state string, transient bool) error {
	// An attempt pinned to an older curation policy can still be ended:
	// a configuration change must not leave it holding a slot forever.
	attempt, err := s.loadPinned(ctx, tx, in, true)
	if err != nil {
		return err
	}
	switch attempt.State {
	case StateRunning, StateReview, StateParked:
	default:
		return nil
	}
	// A reservation is written only after every local check passed, just
	// before the create request. One marked failed after the forge found
	// no pull request (a stale base) has none. One reopened by an operator
	// retry may still have one until the forge has been asked again.
	var mayHavePR bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM operation_ledger WHERE workspace_id=$1 AND attempt_id=$2 AND kind='pr'
            AND (status<>'failed' OR error_code='operator-retry'))`,
		s.Workspace, in.AttemptID).Scan(&mayHavePR); err != nil {
		return err
	}
	mayHavePR = mayHavePR || attempt.State == StateReview || attempt.State == StateParked
	if !mayHavePR && attempt.ProposalID == "" {
		if err := s.releaseFeedback(ctx, tx, in.AttemptID); err != nil {
			return err
		}
	}
	reason := "activity-" + state
	if mayHavePR {
		reason = "pending-pr-" + state
	} else {
		var gapState string
		if err := tx.QueryRow(ctx, `SELECT state FROM gap_reports WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, s.Workspace, in.GapID).Scan(&gapState); err != nil {
			return err
		}
		target := state
		if transient {
			// Infrastructure says nothing about the gap. It goes back to
			// triaged, the state the drain retries from, instead of a
			// terminal failure. This is the one path that moves a gap back
			// from investigating or proposal-ready; the move is recorded in
			// the gap history like any other.
			reason, target = ResultFailedTransient, domain.StateTriaged
			if !requeueable[gapState] {
				target = ""
			}
		}
		if target != "" && target != gapState && (transient || domain.CanTransition(gapState, target)) {
			if _, err := tx.Exec(ctx, `UPDATE gap_reports SET state=$3,updated_at=now() WHERE workspace_id=$1 AND id=$2`, s.Workspace, in.GapID, target); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO gap_events(id,workspace_id,gap_id,from_state,to_state,actor,reason,correlation_id)
                    VALUES($1,$2,$3,$4,$5,'investigation',$6,$7)`, uuid.NewString(), s.Workspace, in.GapID, gapState, target, reason, in.AttemptID); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET state=$3,result=$4,ended_at=now() WHERE (workspace_id,id)=($1,$2)`,
		s.Workspace, in.AttemptID, state, reason); err != nil {
		return err
	}
	_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: "attempt-" + state,
		ObjectType: "attempt", ObjectID: in.AttemptID, Details: map[string]string{"reason": reason}})
	return err
}
