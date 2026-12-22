// Package publication validates and installs complete Git knowledge releases.
package publication

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	// ErrUnmapped means a release request named a pull request or gap with no
	// persisted mapping.
	ErrUnmapped = errors.New("unmapped PR or gap")
	// ErrIdentity means the repository, branch, installation or PR mapping does
	// not match the configured publication identity.
	ErrIdentity = errors.New("publication identity mismatch")
	// ErrHeld means the workspace publication hold is in force.
	ErrHeld = errors.New("publication is held")
	// ErrStale means the lease, baseline or staged candidate changed under the
	// caller, which must re-read state before trying again.
	ErrStale = errors.New("publication lease or baseline changed")
	// ErrRejected means a candidate failed a release gate. Specific gates wrap it.
	ErrRejected = errors.New("publication candidate rejected")
	// ErrQuarantined is a rejection. A quarantined commit or its invalid content
	// cannot be promoted until a reviewed remediation passes every gate.
	ErrQuarantined = fmt.Errorf("%w: release or content is quarantined", ErrRejected)
)

// Service validates merged Git trees, runs the release gate and moves one
// workspace's published pointer.
type Service struct {
	DB           *postgres.DB
	Index        *index.Service
	Forge        publish.Forge
	Workspace    string
	Identity     publish.Identity
	CasesPath    string
	PolicyDigest string
	// Retrieval ranks both sides of the retrieval evaluation: the pinned
	// baseline and the private candidate. One value serves both, so a
	// candidate is never scored by an algorithm that will not serve it (section retrieval).
	// The zero value is the default full-text ranking.
	Retrieval retrieval.Engine
	// RetrievalCasesPath is the optional labelled benchmark (section retrieval). When set,
	// the candidate must not lower held-out critical recall or MRR against the
	// baseline and must expose no forbidden item. It joins the dataset digest.
	RetrievalCasesPath string
	// NonCriticalRegressionBudget is how many non-critical golden cases may
	// move from pass to fail before the gate rejects a candidate. The zero
	// value blocks any regression; a critical regression always blocks.
	NonCriticalRegressionBudget int
	// Sources returns the evidence a query names: only versions that are
	// registered and shareable now, from storage, never from a provider. What
	// it leaves out counts as no evidence.
	Sources func(context.Context, EvidenceQuery) (EvidenceSet, error)
	// EnforceSources makes the shared source permission decision part of the
	// release gate (source connectors): every source a tree cites must be registered and
	// shareable at evaluation, at promotion and at rollback, and the release's
	// reverse links are written with the release. Production wiring sets it.
	// A nil-registry fixture leaves it off.
	EnforceSources bool
	// DataAccess is the contract policy (data-access contracts). The zero value is the default.
	DataAccess dataaccess.Policy
	// Lifecycle is the lifecycle and authority policy (knowledge lifecycle). The zero value is
	// the unconfigured policy: completeness is advisory and structure is still
	// checked.
	Lifecycle lifecycle.Policy
	// Execution is the agent execution replay gate (execution replay). The zero value is
	// off, and a service with it off is unchanged.
	Execution ExecutionGate
	// MaxAttempts is how many transient failures finish an operation as
	// rejected. Zero is the default, 20. Production wiring reads it from
	// AKF_PUBLICATION_MAX_ATTEMPTS (runtime.NewPublication).
	MaxAttempts int
	// NotifyReleases writes a release notification outbox row in the
	// promotion transaction (notify.go). Off unless notifications are
	// configured.
	NotifyReleases bool
	// AllowURIPrefixChange lets a release change the bundle's
	// x-akf-uri-prefix against the baseline. Off, such a release is rejected
	// (uri-prefix-changed): a new prefix renames every item, which breaks the
	// URI keys of feedback and experience links. Production wiring sets it
	// from AKF_ALLOW_URI_PREFIX_CHANGE (runtime.NewPublication) for one
	// deployment.
	AllowURIPrefixChange bool

	hooks testHooks
}

// testHooks pause the service at crash and race boundaries in tests. They are
// unexported so no other package can install them.
type testHooks struct {
	beforePromoteCAS func()
}

// Request asks for a publication evaluation of the default-branch head.
type Request struct {
	Trigger       string
	DeliveryID    string
	ObservedSHA   string
	PRNumber      int
	GapID         string
	Event         string
	PayloadDigest string
}

type operation struct {
	id, trigger, proposal string
	token                 int64
	attempts              int
	// retain keeps a passing private index so a control action can install it.
	retain bool
	// full applies the merge-evidence gate for an evaluation with no queue row.
	full bool
	// clearing names a quarantined SHA that is being revalidated for release.
	clearing string
	// pending are quarantines about to be recorded, applied to this evaluation.
	pending []quarantineRecord
}

// Baseline is the workspace's active release, generation and hold state.
type Baseline struct {
	SHA, ReleaseID string
	Generation     int64
	Held           bool
}

// Receipt is the recorded outcome of evaluating one tree against a baseline.
type Receipt struct {
	CandidateID string
	Baseline
	SHA, TreeDigest, PolicyDigest, DatasetDigest, EvaluatorDigest string
	Outcome, Reason                                               string
	Before, After                                                 evaluations.Report
	// TreeDigest is the digest of the Git tree and ServedDigest of the tree
	// served from it. They differ only while files are withheld.
	ServedDigest string
	Withheld     []Withheld
}

// RequestRelease validates req and enqueues a durable publication operation.
// It returns the operation ID.
func (s *Service) RequestRelease(ctx context.Context, req Request) (string, error) {
	if err := s.validRequest(req); err != nil {
		return "", err
	}
	var id string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		id, err = s.enqueueTx(ctx, tx, req)
		return err
	})
	return id, wrapOp("enqueue publication", err)
}

func (s *Service) validRequest(req Request) error {
	if s.Identity.Repository == "" || s.Identity.Branch == "" || s.Identity.Installation == "" {
		return ErrIdentity
	}
	if len(req.DeliveryID) > 128 || (req.ObservedSHA != "" && !shaPattern.MatchString(req.ObservedSHA)) {
		return ErrIdentity
	}
	return nil
}

// enqueueTx records one durable request. It locks the workspace row first, so
// it serialises with promotion, hold, rollback and resume. A held workspace
// still accepts requests: validation and observation are allowed, promotion is not.
func (s *Service) enqueueTx(ctx context.Context, tx pgx.Tx, req Request) (string, error) {
	var id string
	var repository string
	if err := tx.QueryRow(ctx, `SELECT knowledge_repo FROM workspaces WHERE id=$1 FOR UPDATE`, s.Workspace).Scan(&repository); err != nil {
		return "", err
	}
	if !strings.EqualFold(repository, s.Identity.Repository) {
		return "", ErrIdentity
	}
	if req.DeliveryID != "" {
		err := tx.QueryRow(ctx, `SELECT id::text FROM publication_operations WHERE workspace_id=$1 AND delivery_id=$2`, s.Workspace, req.DeliveryID).Scan(&id)
		if !errors.Is(err, pgx.ErrNoRows) {
			return id, err
		}
	}
	if req.Event != "" && req.PayloadDigest != "" {
		err := tx.QueryRow(ctx, `SELECT o.id::text FROM webhook_deliveries d
			JOIN publication_operations o ON (o.workspace_id, o.delivery_id)=(d.workspace_id, d.delivery_id)
			WHERE d.workspace_id=$1 AND d.event=$2 AND d.payload_digest=$3`, s.Workspace, req.Event, req.PayloadDigest).Scan(&id)
		if !errors.Is(err, pgx.ErrNoRows) {
			return id, err
		}
	}
	if req.Trigger == "reconcile" {
		err := tx.QueryRow(ctx, `SELECT id::text FROM publication_operations WHERE workspace_id=$1 AND trigger='reconcile'
            AND state IN ('queued','validating','staged')`, s.Workspace).Scan(&id)
		if !errors.Is(err, pgx.ErrNoRows) {
			return id, err
		}
	}
	var proposal string
	if req.Trigger == "pr-merge" || req.Trigger == "pr-head" {
		if req.PRNumber == 0 && req.GapID == "" {
			return "", ErrUnmapped
		}
		err := tx.QueryRow(ctx, `SELECT id::text FROM proposals WHERE workspace_id=$1 AND forge_repository=$2
            AND forge_installation=$3 AND forge_base_branch=$4 AND git_pr_number>0
            AND ($5=0 OR git_pr_number=$5) AND ($6='' OR $6=ANY(gap_ids::text[]))
            ORDER BY created_at DESC LIMIT 1`, s.Workspace, s.Identity.Repository, s.Identity.Installation,
			s.Identity.Branch, req.PRNumber, req.GapID).Scan(&proposal)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrUnmapped
		}
		if err != nil {
			return "", err
		}
		// A request with no delivery id (the review API's merge signal) is
		// single-flight per proposal: it joins an operation for the same
		// proposal that has not started yet, so repeated calls cannot queue
		// unbounded validations ahead of real deliveries. One already
		// running may have read the head before the merge, so it is not
		// joined.
		if req.DeliveryID == "" {
			err := tx.QueryRow(ctx, `SELECT id::text FROM publication_operations WHERE workspace_id=$1 AND trigger=$2
                AND proposal_id=$3::uuid AND state='queued' ORDER BY created_at LIMIT 1`, s.Workspace, req.Trigger, proposal).Scan(&id)
			if !errors.Is(err, pgx.ErrNoRows) {
				return id, err
			}
		}
	}
	if req.DeliveryID != "" {
		if _, err := tx.Exec(ctx, `INSERT INTO webhook_deliveries(workspace_id,delivery_id,event,payload_digest) VALUES ($1,$2,NULLIF($3,''),NULLIF($4,''))
            ON CONFLICT DO NOTHING`, s.Workspace, req.DeliveryID, req.Event, req.PayloadDigest); err != nil {
			return "", err
		}
	}
	id = uuid.NewString()
	_, err := tx.Exec(ctx, `INSERT INTO publication_operations(workspace_id,id,trigger,repository,branch,installation,
        observed_sha,proposal_id,delivery_id) VALUES ($1,$2,$3,$4,$5,$6,$7,NULLIF($8,'')::uuid,NULLIF($9,''))`,
		s.Workspace, id, req.Trigger, s.Identity.Repository, s.Identity.Branch, s.Identity.Installation, req.ObservedSHA, proposal, req.DeliveryID)
	return id, err
}

// Baseline reads the workspace's active release, generation and hold.
func (s *Service) Baseline(ctx context.Context) (Baseline, error) {
	var base Baseline
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT published_sha,coalesce(active_release_id::text,''),publication_generation,publication_hold
            FROM workspaces WHERE id=$1`, s.Workspace).Scan(&base.SHA, &base.ReleaseID, &base.Generation, &base.Held)
	})
	return base, wrapOp("read baseline", err)
}

// leaseDuration is how long a claim is exclusive. runDeadline bounds one run
// strictly below it, and finishTimeout bounds the terminal write that follows,
// so a run that hits its deadline still records its result inside the lease.
const (
	leaseDuration = 5 * time.Minute
	runDeadline   = leaseDuration - time.Minute
	finishTimeout = 30 * time.Second
)

func (s *Service) claim(ctx context.Context) (operation, error) {
	var op operation
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE publication_operations SET state='validating',lease_token=lease_token+1,
            attempts=attempts+1, lease_until=now()+make_interval(secs => $5) WHERE (workspace_id,id) = (
                SELECT workspace_id,id FROM publication_operations WHERE workspace_id=$1
                AND repository=$2 AND branch=$3 AND installation=$4 AND available_at<=now()
                AND (state='queued' OR (state IN ('validating','staged') AND lease_until<=now()))
                ORDER BY available_at,created_at LIMIT 1 FOR UPDATE SKIP LOCKED
            ) RETURNING id::text, trigger,coalesce(proposal_id::text,''),lease_token,attempts`,
			s.Workspace, s.Identity.Repository, s.Identity.Branch, s.Identity.Installation, leaseDuration.Seconds()).Scan(&op.id, &op.trigger, &op.proposal, &op.token, &op.attempts)
	})
	return op, err
}

func (s *Service) lockOperation(ctx context.Context, tx pgx.Tx, op operation) error {
	if op.id == "" {
		return nil
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM publication_operations WHERE workspace_id=$1 AND id=$2 AND lease_token=$3
        AND state IN ('validating','staged') AND lease_until>clock_timestamp() FOR UPDATE`, s.Workspace, op.id, op.token).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStale
	}
	return err
}

// lockFinish locks the operation for a terminal write. Only the lease token is
// fenced, not the lease expiry: every claim increments the token, so a matching
// token means no other worker has claimed the operation since, and a run whose
// lease lapsed can still record its result (or its retry exhaustion) instead of
// leaving the row to be reclaimed forever. A stale worker gets ErrStale.
func (s *Service) lockFinish(ctx context.Context, tx pgx.Tx, op operation) error {
	if op.id == "" {
		return nil
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM publication_operations WHERE workspace_id=$1 AND id=$2 AND lease_token=$3
        AND state IN ('validating','staged') FOR UPDATE`, s.Workspace, op.id, op.token).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStale
	}
	return err
}

func (s *Service) finish(ctx context.Context, op operation, state, reason string) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockFinish(ctx, tx, op); err != nil {
			return err
		}
		return s.finishTx(ctx, tx, op, state, reason)
	})
}

// defaultMaxAttempts is the transient-failure budget of an operation when
// Service.MaxAttempts is zero.
const defaultMaxAttempts = 20

func (s *Service) maxAttempts() int {
	if s.MaxAttempts > 0 {
		return s.MaxAttempts
	}
	return defaultMaxAttempts
}

// finishRequeue returns an operation interrupted by its caller (a worker
// shutdown) to the queue at once and gives back the attempt its claim
// counted. It moves no pointer.
func (s *Service) finishRequeue(ctx context.Context, op operation, reason string) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockFinish(ctx, tx, op); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE publication_operations SET state='queued',lease_until=NULL,
            attempts=GREATEST(attempts-1, 0),available_at=now()
            WHERE workspace_id=$1 AND id=$2`, s.Workspace, op.id); err != nil {
			return err
		}
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "publication", Action: "publication-queued", ObjectID: op.id, ObjectType: "publication",
			Details: map[string]any{"reason": reason}})
		return err
	})
}

// finishRetry requeues a transient failure. The wait doubles from 15s and
// stops at 15 minutes. attempts was incremented when the row was claimed.
func (s *Service) finishRetry(ctx context.Context, op operation, reason string) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockFinish(ctx, tx, op); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE publication_operations SET state='queued',lease_until=NULL,
            available_at=now() + least(interval '15 seconds' * power(2::numeric, GREATEST(attempts-1, 0)), interval '15 minutes')
            WHERE workspace_id=$1 AND id=$2`, s.Workspace, op.id); err != nil {
			return err
		}
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "publication", Action: "publication-queued", ObjectID: op.id, ObjectType: "publication",
			Details: map[string]any{"reason": reason}})
		return err
	})
}

func (s *Service) finishTx(ctx context.Context, tx pgx.Tx, op operation, state, reason string) error {
	if _, err := tx.Exec(ctx, `UPDATE publication_operations SET state=$3,lease_until=NULL,available_at=now()+interval '15 seconds'
        WHERE workspace_id=$1 AND id=$2`, s.Workspace, op.id, state); err != nil {
		return err
	}
	_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "publication", Action: "publication-" + state, ObjectID: op.id, ObjectType: "publication",
		Details: map[string]any{"reason": reason}})
	return err
}

func (s *Service) saveReceipt(ctx context.Context, op operation, proposal string, receipt Receipt) error {
	raw, err := json.Marshal([2]evaluations.Report{receipt.Before, receipt.After})
	if err != nil {
		return err
	}
	withheld := []byte("[]")
	if len(receipt.Withheld) > 0 {
		if withheld, err = json.Marshal(receipt.Withheld); err != nil {
			return err
		}
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockOperation(ctx, tx, op); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,operation_id,proposal_id,lease_token,
            baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results,served_digest,withheld)
            VALUES ($1,$2,NULLIF($3,'')::uuid,NULLIF($4,'')::uuid,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
			s.Workspace, receipt.CandidateID, op.id, proposal, op.token, receipt.Baseline.SHA, receipt.Generation, receipt.SHA,
			receipt.TreeDigest, receipt.PolicyDigest, receipt.DatasetDigest, receipt.EvaluatorDigest, receipt.Outcome, receipt.Reason, raw,
			receipt.ServedDigest, withheld)
		if err != nil || op.id == "" {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE publication_operations SET state='staged' WHERE workspace_id=$1 AND id=$2`, s.Workspace, op.id)
		return err
	})
}

func (s *Service) promote(ctx context.Context, claim operation, candidateID string, expectedGeneration int64) (string, error) {
	var receipt Receipt
	var op operation
	var withheld []byte
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(operation_id::text,''),lease_token,baseline_sha,generation,git_sha,tree_digest,
            policy_digest,dataset_digest,evaluator_digest,outcome,served_digest,withheld FROM publication_receipts WHERE workspace_id=$1 AND candidate_id=$2`, s.Workspace, candidateID).
			Scan(&op.id, &op.token, &receipt.Baseline.SHA, &receipt.Generation, &receipt.SHA, &receipt.TreeDigest, &receipt.PolicyDigest,
				&receipt.DatasetDigest, &receipt.EvaluatorDigest, &receipt.Outcome, &receipt.ServedDigest, &withheld)
	})
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(withheld, &receipt.Withheld); err != nil {
		return "", err
	}
	if op.id == "" || receipt.Outcome != "passed" || receipt.Generation != expectedGeneration || receipt.PolicyDigest != s.PolicyDigest {
		return "", ErrStale
	}
	if claim.id != "" {
		if claim.id != op.id {
			return "", ErrStale
		}
		op = claim
	}
	dataset, _, err := s.dataset()
	if err != nil {
		return "", err
	}
	if dataset != receipt.DatasetDigest || s.evaluator() != receipt.EvaluatorDigest {
		return "", ErrStale
	}
	// The replay gate fences promotion: the comparison must still match its
	// trials and still be bound to this baseline, generation and policy.
	if s.Execution.Enabled {
		if err := s.verifyExecutionReceipt(ctx, candidateID, receipt, expectedGeneration); err != nil {
			return "", err
		}
	}
	head, err := s.head(ctx)
	if err != nil {
		return "", err
	}
	if head != receipt.SHA {
		ahead, err := s.Forge.IsAncestor(ctx, receipt.SHA, head)
		if err != nil {
			return "", err
		}
		if ahead {
			return "", publish.ErrStaleBase
		}
		return "", fmt.Errorf("%w: default head diverged", ErrRejected)
	}
	var id string
	if s.hooks.beforePromoteCAS != nil {
		s.hooks.beforePromoteCAS()
	}
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var current Baseline
		if err := tx.QueryRow(ctx, `SELECT published_sha,publication_generation,publication_hold,coalesce(active_release_id::text,'')
            FROM workspaces WHERE id=$1 FOR UPDATE`, s.Workspace).Scan(&current.SHA, &current.Generation, &current.Held, &current.ReleaseID); err != nil {
			return err
		}
		// The persisted control state is read under the workspace row lock, so a
		// hold, rollback or quarantine that committed first always wins.
		if current.Held {
			return ErrHeld
		}
		if current.SHA != receipt.Baseline.SHA || current.Generation != expectedGeneration {
			return ErrStale
		}
		var quarantined bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL)`,
			s.Workspace, receipt.SHA).Scan(&quarantined); err != nil {
			return err
		}
		if quarantined {
			return ErrQuarantined
		}
		if err := s.lockOperation(ctx, tx, op); err != nil {
			return err
		}
		var staged bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM publication_candidates WHERE workspace_id=$1 AND id=$2
            AND operation_id=$3 AND tree_digest=$4 AND expires_at>clock_timestamp())`,
			s.Workspace, candidateID, op.id, receipt.TreeDigest).Scan(&staged); err != nil {
			return err
		}
		if !staged {
			return ErrStale
		}
		id = uuid.NewString()
		if err := tx.QueryRow(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id,served_digest)
            VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING RETURNING id::text`, s.Workspace, id, s.Identity.Repository, receipt.SHA, receipt.TreeDigest,
			receipt.PolicyDigest, receipt.DatasetDigest, candidateID, receipt.ServedDigest).Scan(&id); errors.Is(err, pgx.ErrNoRows) {
			if err := tx.QueryRow(ctx, `SELECT id::text FROM knowledge_releases WHERE workspace_id=$1 AND repository=$2 AND git_sha=$3
                AND tree_digest=$4 AND policy_digest=$5 AND dataset_digest=$6 AND served_digest=$7`, s.Workspace, s.Identity.Repository, receipt.SHA,
				receipt.TreeDigest, receipt.PolicyDigest, receipt.DatasetDigest, receipt.ServedDigest).Scan(&id); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := unprunePromotedTx(ctx, tx, s.Workspace, id); err != nil {
			return err
		}
		if s.EnforceSources {
			if err := s.linkRelease(ctx, tx, id, candidateKey(candidateID)); err != nil {
				return err
			}
		}
		// A release that changes the text of a withdrawn item is the reviewed
		// remediation that lifts the withdrawal. Nothing else does.
		if _, err := governance.LiftTx(ctx, tx, s.Workspace, id, candidateKey(candidateID), s.Lifecycle.Version()); err != nil {
			return err
		}
		if err := installIndex(ctx, tx, s.Workspace, candidateID, current.SHA, receipt.SHA); err != nil {
			return err
		}
		if len(receipt.Withheld) > 0 {
			var before []Withheld
			if current.ReleaseID != "" {
				if before, err = withheldTx(ctx, tx, s.Workspace, current.ReleaseID); err != nil {
					return err
				}
			}
			if err := auditWithheldTx(ctx, tx, s.Workspace, receipt.SHA, before, receipt.Withheld); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET published_sha=$2,last_safe_release_id=coalesce(active_release_id,last_safe_release_id),
            active_release_id=$3,active_publication_receipt_id=$4,retrieval_unavailable=false,publication_generation=publication_generation+1
            WHERE id=$1`, s.Workspace, receipt.SHA, id, candidateID); err != nil {
			return err
		}
		if s.NotifyReleases {
			if err := insertReleaseNotification(ctx, tx, s.Workspace, id, receipt.SHA, len(receipt.Withheld)); err != nil {
				return err
			}
		}
		return s.finishTx(ctx, tx, op, "promoted", "verified release installed")
	})
	return id, err
}

func installIndex(ctx context.Context, tx pgx.Tx, ws, candidate, base, sha string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM knowledge_items WHERE workspace_id=$1 AND git_sha=$2`, ws, sha); err != nil {
		return err
	}
	if base != "" && base != sha {
		for _, table := range []string{"knowledge_items", "knowledge_search_index"} {
			if _, err := tx.Exec(ctx, `UPDATE `+table+` SET superseded_by=$3 WHERE workspace_id=$1 AND git_sha=$2 AND superseded_by IS NULL`, ws, base, sha); err != nil {
				return err
			}
		}
	}
	var count int64
	for _, table := range []string{"knowledge_items", "knowledge_search_index"} {
		tag, err := tx.Exec(ctx, `UPDATE `+table+` SET git_sha=$3 WHERE workspace_id=$1 AND git_sha=$2`, ws, candidateKey(candidate), sha)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 || (count != 0 && count != tag.RowsAffected()) {
			return ErrStale
		}
		count = tag.RowsAffected()
	}
	return nil
}

func (s *Service) registerCandidate(ctx context.Context, op operation, receipt Receipt) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockOperation(ctx, tx, op); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO publication_candidates(workspace_id,id,operation_id,tree_digest)
            VALUES($1,$2,NULLIF($3,'')::uuid,$4)`, s.Workspace, receipt.CandidateID, op.id, receipt.TreeDigest)
		return err
	})
}

func (s *Service) priorReceipt(ctx context.Context, op operation, receipt Receipt) (string, error) {
	var previous string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.lockOperation(ctx, tx, op); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT r.candidate_id::text FROM publication_receipts r
            JOIN publication_candidates c ON (c.workspace_id,c.id)=(r.workspace_id,r.candidate_id)
            WHERE r.workspace_id=$1 AND r.operation_id=$2 AND r.baseline_sha=$3 AND r.generation=$4
            AND r.git_sha=$5 AND r.tree_digest=$6 AND r.policy_digest=$7 AND r.dataset_digest=$8 AND r.evaluator_digest=$9 AND r.served_digest=$10
            AND r.outcome='passed' AND c.expires_at>clock_timestamp()
            AND EXISTS(SELECT 1 FROM knowledge_items k WHERE k.workspace_id=r.workspace_id AND k.git_sha='candidate:'||r.candidate_id::text)
            ORDER BY r.created_at DESC LIMIT 1`,
			s.Workspace, op.id, receipt.Baseline.SHA, receipt.Generation, receipt.SHA, receipt.TreeDigest,
			receipt.PolicyDigest, receipt.DatasetDigest, receipt.EvaluatorDigest, receipt.ServedDigest).Scan(&previous)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	return previous, err
}

// linkRelease writes the reverse links and manifest of a release in the
// promotion transaction and refuses the promotion if any cited source is not
// shareable now. The workspace row is locked, so a revocation that committed
// first has already bumped the generation and a later one waits for this
// transaction.
func (s *Service) linkRelease(ctx context.Context, tx pgx.Tx, releaseID, itemKey string) error {
	built, err := sources.BuildLinksTx(ctx, tx, s.Workspace, releaseID, itemKey, sources.ManifestComplete)
	if err != nil {
		return err
	}
	if !built.Complete {
		return fmt.Errorf("%w: source-unregistered", ErrRejected)
	}
	ok, err := sources.LinksAllowedTx(ctx, tx, s.Workspace, releaseID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: source-revoked", ErrRejected)
	}
	return nil
}
