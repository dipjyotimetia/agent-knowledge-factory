package publication

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Errors returned by the control plane. The CLI maps them to stable messages.
var (
	// ErrGeneration means the expected generation is not the persisted one.
	ErrGeneration = errors.New("publication generation changed")
	// ErrNotHeld means a resume was requested for a workspace in normal mode.
	ErrNotHeld = errors.New("publication is not held")
	// ErrOperatorRole means the connection lacks the akf_operator capability.
	ErrOperatorRole = errors.New("the operator database role is required")
	// ErrControlInput is a malformed reason, note, SHA or generation.
	ErrControlInput = errors.New("invalid publication control input")
	// ErrRollbackTarget wraps every reason a rollback target is refused.
	ErrRollbackTarget = errors.New("rollback target refused")
	// ErrResumeRejected means validation of the current head failed. The
	// workspace stays held.
	ErrResumeRejected = errors.New("resume validation failed")
	// ErrClearRejected means revalidation of a quarantined commit failed.
	ErrClearRejected = errors.New("quarantine revalidation failed")
	// ErrNoQuarantine means there is no open quarantine for the SHA.
	ErrNoQuarantine = errors.New("no open quarantine for that commit")
)

// TargetError carries the stable code for a refused rollback target. Cause is
// kept for diagnosis and is not part of the message.
type TargetError struct {
	Code  string
	Cause error
}

func (e *TargetError) Error() string { return "rollback target refused: " + e.Code }
func (e *TargetError) Unwrap() error { return e.Cause }
func (e *TargetError) Is(target error) bool {
	return target == ErrRollbackTarget
}

// Operator reasons are stable codes. Free text goes in the bounded Note.
var reasonCodes = map[string]bool{
	"incident": true, "bad-release": true, "regression-confirmed": true, "source-revoked": true,
	"policy-change": true, "security-review": true, "maintenance": true, "remediation-reviewed": true,
	"false-positive": true, "other": true,
}

// ReasonCodes returns the accepted operator reason codes in sorted order.
func ReasonCodes() []string {
	out := make([]string, 0, len(reasonCodes))
	for code := range reasonCodes {
		out = append(out, code)
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

var (
	outcomePattern = regexp.MustCompile(`^[a-z0-9-]{0,48}$`)
)

// Operator is a trusted local administrator. It is built from local
// configuration, never from a request, flag or token presented by a client.
type Operator struct{ id string }

// NewOperator validates the configured operator actor ID.
func NewOperator(id string) (Operator, error) {
	if !domain.ValidOperatorID(id) {
		return Operator{}, fmt.Errorf("%w: operator actor id", ErrControlInput)
	}
	return Operator{id: id}, nil
}

// ID is the audited actor identity.
func (o Operator) ID() string { return o.id }

// Control mutates the persisted publication control state. Only the local
// operator CLI constructs it. The HTTP API, MCP server and workers hold a
// Service, which has no control methods.
type Control struct {
	svc      *Service
	operator Operator
}

// NewControl binds the release service to an authenticated operator.
func NewControl(svc *Service, operator Operator) (*Control, error) {
	if svc == nil || svc.DB == nil || operator.id == "" {
		return nil, ErrOperatorRole
	}
	return &Control{svc: svc, operator: operator}, nil
}

// ControlRequest is the input for one control command.
type ControlRequest struct {
	// ExpectedGeneration is the generation the operator observed. Every
	// command except hold requires it. Hold uses it as a guard when set.
	ExpectedGeneration *int64
	Reason             string
	Note               string
	SHA                string
	// QuarantinePrevious also quarantines the release being rolled back from.
	QuarantinePrevious bool
}

// ControlResult describes the persisted outcome. It never contains content.
type ControlResult struct {
	EventID    string `json:"event_id"`
	Kind       string `json:"kind"`
	Replayed   bool   `json:"replayed"`
	NoChange   bool   `json:"no_change"`
	Generation int64  `json:"generation"`
	Before     int64  `json:"before"`
	// ActiveSHA and ActiveReleaseID are empty when retrieval is disabled.
	ActiveSHA            string `json:"active_sha"`
	ActiveReleaseID      string `json:"active_release_id"`
	RetrievalUnavailable bool   `json:"retrieval_unavailable"`
	OperationID          string `json:"operation_id"`
	// Outcome is the stable code for a rejected command.
	Outcome string `json:"outcome"`
	// ActiveApplicability is "unknown" when a quarantine could not be matched
	// to the active tree because the forge was unavailable.
	ActiveApplicability string `json:"active_applicability"`
}

type workspaceState struct {
	generation  int64
	held        bool
	sha         string
	releaseID   string
	receiptID   string
	lastSafe    string
	unavailable bool
	holdReason  string
	repository  string
}

func (c *Control) lock(ctx context.Context, tx pgx.Tx) (workspaceState, error) {
	return scanState(ctx, tx, c.svc.Workspace, workspaceStateQuery+` FOR UPDATE`)
}

// workspaceStateQuery reads the control fields of a workspace. lock appends
// FOR UPDATE; read uses it as is.
const workspaceStateQuery = `SELECT publication_generation,publication_hold,published_sha,coalesce(active_release_id::text,''),
        coalesce(active_publication_receipt_id::text,''),coalesce(last_safe_release_id::text,''),retrieval_unavailable,hold_reason_code,knowledge_repo
        FROM workspaces WHERE id=$1`

func scanState(ctx context.Context, tx pgx.Tx, workspace, query string) (workspaceState, error) {
	var st workspaceState
	err := tx.QueryRow(ctx, query, workspace).
		Scan(&st.generation, &st.held, &st.sha, &st.releaseID, &st.receiptID, &st.lastSafe, &st.unavailable, &st.holdReason, &st.repository)
	return st, err
}

// requireRole makes the database, not the process, the authority. Control
// state is only writable from the operator capability.
func (c *Control) requireRole(ctx context.Context, tx pgx.Tx) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT akf_is_operator()`).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrOperatorRole
	}
	return nil
}

// authorize fails fast, before any validation or forge work, when the
// connection does not carry the operator capability. Each mutation also
// re-checks inside its own transaction.
func (c *Control) authorize(ctx context.Context) error {
	return c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return c.requireRole(ctx, tx)
	})
}

func validateReason(reason, note string) error {
	if !reasonCodes[reason] {
		return fmt.Errorf("%w: reason must be one of %s", ErrControlInput, strings.Join(ReasonCodes(), ", "))
	}
	if len(note) > 200 {
		return fmt.Errorf("%w: note is longer than 200 bytes", ErrControlInput)
	}
	for _, r := range note {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return fmt.Errorf("%w: note contains a control character", ErrControlInput)
		}
	}
	if note != "" && (len(policy.ScanSecrets("note", note)) != 0 || policy.Redact(note) != note) {
		return fmt.Errorf("%w: note looks like a secret", ErrControlInput)
	}
	return nil
}

func validateSHA(sha string) error {
	if !shaPattern.MatchString(sha) {
		return fmt.Errorf("%w: a full 40 character lowercase commit SHA is required", ErrControlInput)
	}
	return nil
}

func needGeneration(req ControlRequest) error {
	if req.ExpectedGeneration == nil || *req.ExpectedGeneration < 0 {
		return fmt.Errorf("%w: the expected generation is required", ErrControlInput)
	}
	return nil
}

// requestDigest is the canonical idempotency key. It excludes server time.
func (c *Control) requestDigest(kind string, expected int64, sha, reason, note string, flags ...string) string {
	// cannot fail: the value is strings, an int64 and a string slice.
	raw, _ := json.Marshal(struct {
		Workspace string   `json:"workspace"`
		Kind      string   `json:"kind"`
		Expected  int64    `json:"expected_generation"`
		SHA       string   `json:"sha"`
		Reason    string   `json:"reason"`
		Note      string   `json:"note"`
		Flags     []string `json:"flags"`
	}{c.svc.Workspace, kind, expected, sha, reason, note, flags})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type controlEvent struct {
	id, kind, outcome, reason, outcomeCode, note, sha, digest string
	expected                                                  *int64
	before, after                                             int64
	previousRelease, targetRelease                            string
	previousReceipt, targetReceipt, operation                 string
}

// record appends the immutable control event and its audit record in the
// caller's transaction, so a state change never exists without both.
func (c *Control) record(ctx context.Context, tx pgx.Tx, actor string, ev controlEvent) error {
	if ev.id == "" {
		ev.id = uuid.NewString()
	}
	if !outcomePattern.MatchString(ev.outcomeCode) {
		ev.outcomeCode = "invalid"
	}
	_, err := tx.Exec(ctx, `INSERT INTO publication_control_events(workspace_id,id,kind,outcome,actor,reason_code,outcome_code,note,
        expected_generation,generation_before,generation_after,request_digest,git_sha,previous_release_id,target_release_id,
        previous_receipt_id,target_receipt_id,operation_id)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NULLIF($14,'')::uuid,NULLIF($15,'')::uuid,NULLIF($16,'')::uuid,
        NULLIF($17,'')::uuid,NULLIF($18,'')::uuid)`,
		c.svc.Workspace, ev.id, ev.kind, ev.outcome, actor, ev.reason, ev.outcomeCode, ev.note, ev.expected, ev.before, ev.after,
		ev.digest, ev.sha, ev.previousRelease, ev.targetRelease, ev.previousReceipt, ev.targetReceipt, ev.operation)
	if err != nil {
		return err
	}
	action := "publication-" + ev.kind
	if ev.outcome == "rejected" {
		action += "-rejected"
	}
	_, err = audit.Append(ctx, tx, c.svc.Workspace, audit.Event{Actor: actor, Action: action, ObjectType: "workspace", ObjectID: c.svc.Workspace,
		Revision: ev.sha, RequestID: ev.id, Details: map[string]any{
			"event": ev.id, "reason_code": ev.reason, "outcome": ev.outcome, "outcome_code": ev.outcomeCode,
			"generation_before": ev.before, "generation_after": ev.after, "target_release": ev.targetRelease,
			"previous_release": ev.previousRelease, "operation": ev.operation}})
	return err
}

// replayed returns the applied result of an identical earlier command.
func (c *Control) replayed(ctx context.Context, tx pgx.Tx, digest string) (ControlResult, bool, error) {
	var res ControlResult
	err := tx.QueryRow(ctx, `SELECT id::text,kind,generation_before,generation_after,coalesce(operation_id::text,'')
        FROM publication_control_events WHERE workspace_id=$1 AND request_digest=$2 AND outcome='applied'`, c.svc.Workspace, digest).
		Scan(&res.EventID, &res.Kind, &res.Before, &res.Generation, &res.OperationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ControlResult{}, false, nil
	}
	if err != nil {
		return ControlResult{}, false, err
	}
	res.Replayed = true
	err = tx.QueryRow(ctx, `SELECT published_sha,coalesce(active_release_id::text,''),retrieval_unavailable FROM workspaces WHERE id=$1`,
		c.svc.Workspace).Scan(&res.ActiveSHA, &res.ActiveReleaseID, &res.RetrievalUnavailable)
	return res, true, err
}

func (c *Control) lookup(ctx context.Context, digest string) (ControlResult, bool, error) {
	var res ControlResult
	var found bool
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		res, found, err = c.replayed(ctx, tx, digest)
		return err
	})
	return res, found, err
}

func (c *Control) result(kind string, before int64, st workspaceState, after int64) ControlResult {
	return ControlResult{Kind: kind, Before: before, Generation: after, ActiveSHA: st.sha, ActiveReleaseID: st.releaseID, RetrievalUnavailable: st.unavailable}
}

// holdTx moves the workspace to held and increments the generation. Callers
// hold the workspace row lock.
func (c *Control) holdTx(ctx context.Context, tx pgx.Tx, reason string) (int64, error) {
	var generation int64
	err := tx.QueryRow(ctx, `UPDATE workspaces SET publication_hold=true,hold_reason_code=$2,hold_actor=$3,held_at=coalesce(held_at,now()),
        publication_generation=publication_generation+1 WHERE id=$1 RETURNING publication_generation`,
		c.svc.Workspace, reason, c.operator.id).Scan(&generation)
	return generation, err
}

// Hold stops every promotion until an operator resumes. It is idempotent: a
// workspace that is already held is left unchanged.
func (c *Control) Hold(ctx context.Context, req ControlRequest) (ControlResult, error) {
	if err := c.authorize(ctx); err != nil {
		return ControlResult{}, err
	}
	if err := validateReason(req.Reason, req.Note); err != nil {
		return ControlResult{}, err
	}
	var res ControlResult
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		st, err := c.lock(ctx, tx)
		if err != nil {
			return err
		}
		if err = c.requireRole(ctx, tx); err != nil {
			return err
		}
		expected := st.generation
		if req.ExpectedGeneration != nil {
			expected = *req.ExpectedGeneration
		}
		digest := c.requestDigest("hold", expected, "", req.Reason, req.Note)
		if replay, ok, err := c.replayed(ctx, tx, digest); err != nil || ok {
			res = replay
			return err
		}
		if expected != st.generation {
			return ErrGeneration
		}
		if st.held {
			res = c.result("hold", st.generation, st, st.generation)
			res.NoChange = true
			return nil
		}
		after, err := c.holdTx(ctx, tx, req.Reason)
		if err != nil {
			return err
		}
		ev := controlEvent{kind: "hold", outcome: "applied", reason: req.Reason, note: req.Note, digest: digest, expected: &expected,
			before: st.generation, after: after, previousRelease: st.releaseID, previousReceipt: st.receiptID}
		ev.id = uuid.NewString()
		if err = c.record(ctx, tx, c.operator.id, ev); err != nil {
			return err
		}
		res = c.result("hold", st.generation, st, after)
		res.EventID = ev.id
		return nil
	})
	return res, err
}

// Status is a content-free view of the persisted control state.
type Status struct {
	Workspace            string     `json:"workspace"`
	Mode                 string     `json:"mode"`
	Generation           int64      `json:"generation"`
	HoldReasonCode       string     `json:"hold_reason_code"`
	HoldActor            string     `json:"hold_actor"`
	HeldAt               *time.Time `json:"held_at,omitempty"`
	ActiveSHA            string     `json:"active_sha"`
	ActiveReleaseID      string     `json:"active_release_id"`
	LastSafeReleaseID    string     `json:"last_safe_release_id"`
	RetrievalUnavailable bool       `json:"retrieval_unavailable"`
	HeadSHA              string     `json:"head_sha"`
	// HeadError is a stable code when the forge head could not be resolved.
	HeadError         string             `json:"head_error"`
	PendingOperations []string           `json:"pending_operations"`
	Quarantines       []QuarantineStatus `json:"quarantines"`
	// Withheld lists the merged files the active release does not serve.
	Withheld []Withheld  `json:"withheld"`
	Proofs   ProofCounts `json:"proofs"`
}

// QuarantineStatus names an open quarantine without content.
type QuarantineStatus struct {
	SHA        string    `json:"sha"`
	ReasonCode string    `json:"reason_code"`
	OpenedAt   time.Time `json:"opened_at"`
	// Resolved is false when the changed content could not be identified, so
	// all descendants stay denied until the quarantine is cleared.
	Resolved bool `json:"resolved"`
}

// ProofCounts separates current proof from historical proof.
type ProofCounts struct {
	Effective   int `json:"effective"`
	Inactive    int `json:"inactive"`
	Invalidated int `json:"invalidated"`
}

// Status returns persisted control state and best-effort forge head. It works
// with any database role and never returns knowledge content.
func (s *Service) Status(ctx context.Context) (Status, error) {
	st := Status{Workspace: s.Workspace, PendingOperations: []string{}, Quarantines: []QuarantineStatus{}, Withheld: []Withheld{}}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var releaseID string
		if err := tx.QueryRow(ctx, `SELECT publication_mode,publication_generation,hold_reason_code,hold_actor,held_at,published_sha,
            coalesce(active_release_id::text,''),coalesce(last_safe_release_id::text,''),retrieval_unavailable
            FROM workspaces WHERE id=$1`, s.Workspace).
			Scan(&st.Mode, &st.Generation, &st.HoldReasonCode, &st.HoldActor, &st.HeldAt, &st.ActiveSHA, &releaseID, &st.LastSafeReleaseID, &st.RetrievalUnavailable); err != nil {
			return err
		}
		st.ActiveReleaseID = releaseID
		if releaseID != "" {
			withheld, err := withheldTx(ctx, tx, s.Workspace, releaseID)
			if err != nil {
				return err
			}
			st.Withheld = withheld
		}
		rows, err := tx.Query(ctx, `SELECT id::text FROM publication_operations WHERE workspace_id=$1
            AND state IN ('queued','validating','staged') ORDER BY created_at,id LIMIT 50`, s.Workspace)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			st.PendingOperations = append(st.PendingOperations, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		qrows, err := tx.Query(ctx, `SELECT git_sha,reason_code,opened_at,invalid_digests IS NOT NULL FROM release_quarantines
            WHERE workspace_id=$1 AND cleared_at IS NULL ORDER BY opened_at,id LIMIT 100`, s.Workspace)
		if err != nil {
			return err
		}
		defer qrows.Close()
		for qrows.Next() {
			var q QuarantineStatus
			if err := qrows.Scan(&q.SHA, &q.ReasonCode, &q.OpenedAt, &q.Resolved); err != nil {
				return err
			}
			st.Quarantines = append(st.Quarantines, q)
		}
		if err := qrows.Err(); err != nil {
			return err
		}
		qrows.Close()
		return tx.QueryRow(ctx, `SELECT
            count(*) FILTER (WHERE e.effect='effective'),
            count(*) FILTER (WHERE e.effect='inactive'),
            count(*) FILTER (WHERE e.effect='invalidated')
            FROM gap_release_effects e WHERE e.workspace_id=$1`, s.Workspace).
			Scan(&st.Proofs.Effective, &st.Proofs.Inactive, &st.Proofs.Invalidated)
	})
	if err != nil {
		return st, fmt.Errorf("publication status: %w", err)
	}
	if s.Forge != nil {
		if _, head, err := s.Forge.Resolve(ctx); err != nil {
			st.HeadError = "forge-unavailable"
		} else {
			st.HeadSHA = head
		}
	}
	return st, nil
}

// GapEffective reports whether a verified gap's proof describes the release
// currently being served. A gap keeps its verified state after a rollback.
// Retrieval proof for a withdrawn release is not currently effective.
func (s *Service) GapEffective(ctx context.Context, gapID string) (bool, string, error) {
	var effective bool
	var reason string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var state string
		err := tx.QueryRow(ctx, `SELECT state FROM gap_reports WHERE workspace_id=$1 AND id=$2`, s.Workspace, gapID).Scan(&state)
		if err != nil {
			return err
		}
		if state != domain.StateVerified {
			reason = "not-verified"
			return nil
		}
		var effect string
		err = tx.QueryRow(ctx, `SELECT e.effect FROM gap_release_effects e JOIN workspaces w ON w.id=e.workspace_id
            WHERE e.workspace_id=$1 AND e.gap_id=$2 AND NOT w.retrieval_unavailable
            ORDER BY (e.effect='effective') DESC, e.updated_at DESC LIMIT 1`, s.Workspace, gapID).Scan(&effect)
		if errors.Is(err, pgx.ErrNoRows) {
			reason = "no-current-proof"
			return nil
		}
		if err != nil {
			return err
		}
		effective, reason = effect == "effective", effect
		return nil
	})
	return effective, reason, wrapOp("gap effect", err)
}
