package procedure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Errors returned by the store.
var (
	// ErrNotFound means no procedure candidate with that ID exists in the
	// workspace. Another workspace's candidate is indistinguishable from it.
	ErrNotFound = errors.New("procedure candidate not found")
	// ErrOperatorRequired means the connection lacks the operator role.
	ErrOperatorRequired = errors.New("resolving a counterexample requires the operator role")
	// ErrInvalidInput is a bad identifier or reason code.
	ErrInvalidInput = errors.New("invalid procedure input")
)

// Store reads and writes the procedure tables of one workspace under row-level
// security. It holds no event content.
type Store struct {
	DB        *postgres.DB
	Workspace string
}

// wilsonLowerPct is the lower bound of a 95 percent Wilson score interval on
// successes out of trials, as a whole percentage rounded down. It is an
// uncertainty figure for a small count, not a probability and not a causal
// claim. It is deterministic for the same inputs.
func wilsonLowerPct(successes, trials int) int {
	if trials <= 0 || successes <= 0 {
		return 0
	}
	const z = 1.959964
	n, p := float64(trials), float64(successes)/float64(trials)
	z2 := z * z
	centre := p + z2/(2*n)
	margin := z * math.Sqrt(p*(1-p)/n+z2/(4*n*n))
	lower := (centre - margin) / (1 + z2/n)
	return max(0, min(100, int(math.Floor(lower*100+1e-9))))
}

const candidateSelect = `SELECT p.candidate_id::text, p.signature, p.task_kind, p.scope, p.entities, p.steps, p.support_runs, p.distinct_actors,
	p.counterexamples, p.competing, p.success_lower_pct, p.escalated, p.existing_skill_refs, c.status
	FROM procedure_candidates p JOIN learning_candidates c ON (c.workspace_id,c.id)=(p.workspace_id,p.candidate_id)`

func scanCandidate(row pgx.Row) (Candidate, error) {
	var c Candidate
	var steps []byte
	var status string
	if err := row.Scan(&c.CandidateID, &c.Signature, &c.TaskKind, &c.Scope, &c.Entities, &steps, &c.DistinctSuccessRuns, &c.DistinctActors,
		&c.FailureCounterexamples, &c.Competing, &c.SuccessLowerPct, &c.Escalated, &c.ExistingSkillRefs, &status); err != nil {
		return Candidate{}, err
	}
	if err := json.Unmarshal(steps, &c.Steps); err != nil {
		return Candidate{}, err
	}
	c.Status, c.Note = learning.Status(status), Note
	if c.Entities == nil {
		c.Entities = []string{}
	}
	if c.ExistingSkillRefs == nil {
		c.ExistingSkillRefs = []string{}
	}
	return c, nil
}

// loadCandidate reads one candidate with its evidence event IDs and receipt.
func loadCandidate(ctx context.Context, tx pgx.Tx, workspace, id string) (Candidate, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Candidate{}, ErrNotFound
	}
	c, err := scanCandidate(tx.QueryRow(ctx, candidateSelect+` WHERE p.workspace_id=$1 AND p.candidate_id=$2`, workspace, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Candidate{}, ErrNotFound
	}
	if err != nil {
		return Candidate{}, err
	}
	rows, err := tx.Query(ctx, `SELECT event_id::text FROM candidate_signals WHERE workspace_id=$1 AND candidate_id=$2 AND counted
		ORDER BY occurred_at, event_id LIMIT 20`, workspace, id)
	if err != nil {
		return Candidate{}, err
	}
	for rows.Next() {
		var ev string
		if err := rows.Scan(&ev); err != nil {
			rows.Close()
			return Candidate{}, err
		}
		c.SourceEvidenceIDs = append(c.SourceEvidenceIDs, ev)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Candidate{}, err
	}
	if c.SourceEvidenceIDs == nil {
		c.SourceEvidenceIDs = []string{}
	}
	c.Receipt, err = loadReceipt(ctx, tx, workspace, id)
	return c, err
}

// Get reads one procedure candidate.
func (s Store) Get(ctx context.Context, id string) (Candidate, error) {
	var c Candidate
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		c, err = loadCandidate(ctx, tx, s.Workspace, id)
		return err
	})
	if err != nil {
		return c, fmt.Errorf("get procedure candidate: %w", err)
	}
	return c, nil
}

// Counterexample is one run that argues against a pattern. It names the run and
// how it counted. It carries no run content.
type Counterexample struct {
	RunID      string     `json:"run_id"`
	Kind       string     `json:"kind"`
	ObservedAt time.Time  `json:"observed_at"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy string     `json:"resolved_by,omitempty"`
	Reason     string     `json:"resolve_reason,omitempty"`
}

// Detail is the operator view of a procedure candidate. It is what the learning
// candidate surface shows next to the shared candidate fields.
type Detail struct {
	Candidate
	Counterexamples []Counterexample `json:"counterexamples"`
}

func loadDetail(ctx context.Context, tx pgx.Tx, workspace, id string) (Detail, error) {
	c, err := loadCandidate(ctx, tx, workspace, id)
	if err != nil {
		return Detail{}, err
	}
	d := Detail{Candidate: c, Counterexamples: []Counterexample{}}
	rows, err := tx.Query(ctx, `SELECT run_id, counter_kind, observed_at, resolved_at, coalesce(resolved_by,''), coalesce(resolve_reason,'')
		FROM procedure_run_links WHERE workspace_id=$1 AND signature=$2 AND role='counterexample' ORDER BY observed_at, run_id LIMIT 50`, workspace, c.Signature)
	if err != nil {
		return Detail{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var x Counterexample
		if err := rows.Scan(&x.RunID, &x.Kind, &x.ObservedAt, &x.ResolvedAt, &x.ResolvedBy, &x.Reason); err != nil {
			return Detail{}, err
		}
		x.ObservedAt = x.ObservedAt.UTC()
		d.Counterexamples = append(d.Counterexamples, x)
	}
	return d, rows.Err()
}

// Detail reads a candidate with its counterexamples.
func (s Store) Detail(ctx context.Context, id string) (Detail, error) {
	var d Detail
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		d, err = loadDetail(ctx, tx, s.Workspace, id)
		return err
	})
	if err != nil {
		return d, fmt.Errorf("procedure candidate detail: %w", err)
	}
	return d, nil
}

// candidateForGap finds the procedure candidate a gap was made from, through
// the shared candidate-to-gap link. A duplicate gap resolves to its canonical
// gap.
func candidateForGap(ctx context.Context, tx pgx.Tx, workspace, gapID string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT l.candidate_id::text FROM candidate_gap_links l
		JOIN procedure_candidates p ON (p.workspace_id,p.candidate_id)=(l.workspace_id,l.candidate_id)
		LEFT JOIN gap_reports g ON (g.workspace_id,g.id)=(l.workspace_id,l.gap_id)
		WHERE l.workspace_id=$1 AND (l.gap_id::text=$2 OR g.canonical_gap_id::text=$2) ORDER BY l.created_at, l.candidate_id LIMIT 1`, workspace, gapID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ResolveCounterexamples records that an operator reviewed the counterexamples
// of a candidate and decided they no longer block it, with a reason code. The
// database refuses the change on any connection without the operator role. A
// resolved counterexample stays on record and is shown as resolved.
func (s Store) ResolveCounterexamples(ctx context.Context, id, operator, reason string) (int, error) {
	if _, err := uuid.Parse(id); err != nil {
		return 0, ErrNotFound
	}
	if !validReason(reason) || operator == "" || len(operator) > 128 {
		return 0, ErrInvalidInput
	}
	n := 0
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		c, err := loadCandidate(ctx, tx, s.Workspace, id)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE procedure_run_links SET resolved_at=now(), resolved_by=$3, resolve_reason=$4
			WHERE workspace_id=$1 AND signature=$2 AND role='counterexample' AND resolved_at IS NULL`, s.Workspace, c.Signature, operator, reason)
		if err != nil {
			return err
		}
		n = int(tag.RowsAffected())
		return nil
	})
	if isPrivilegeError(err) {
		return 0, ErrOperatorRequired
	}
	if err != nil {
		return n, fmt.Errorf("resolve counterexamples: %w", err)
	}
	return n, nil
}

// ResolveReasons are the stable codes an operator may record.
func ResolveReasons() []string {
	return []string{"environment-fault", "fixed-upstream", "not-applicable", "other", "unrelated-check"}
}

func validReason(code string) bool {
	for _, r := range ResolveReasons() {
		if r == code {
			return true
		}
	}
	return false
}

func errorf(format string, args ...any) error { return fmt.Errorf(format, args...) }
