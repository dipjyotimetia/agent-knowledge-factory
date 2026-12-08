package feedback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/jackc/pgx/v5"
)

// LinkInput describes one proposal and the feedback it saw. The feedback IDs
// are the ones the attempt was offered, and Cited are the ones the decision
// used as leads. Nothing else is touched: unrelated feedback keeps its status.
type LinkInput struct {
	ProposalID string
	AttemptID  string
	GapID      string
	Offered    []string
	Cited      []string
	// AffectedPaths are the knowledge paths the proposal edits.
	AffectedPaths []string
	// EvidenceDigests are the digests of the evidence the attempt held. A later
	// attempt may reuse the feedback only with evidence not in this set.
	EvidenceDigests []string
	// SourceDigests are digests of the authoritative sources that validated the
	// proposal's claims. Cited feedback becomes source-backed only when there
	// are some, and only through this evidence-validator path.
	SourceDigests []string
}

// LinkResult counts what LinkProposalTx did.
type LinkResult struct {
	Cited, Considered, Duplicate, Skipped int
}

func dedupSorted(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range in {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// LinkProposalTx records the links of a proposal inside the transaction that
// persists the proposal, so a proposal never exists without its links and a
// retry yields exactly one link per feedback. Rows are locked in ID order, so
// concurrent proposals cannot deadlock or double-cite the same paths.
func (s Store) LinkProposalTx(ctx context.Context, tx pgx.Tx, ws string, in LinkInput) (LinkResult, error) {
	var res LinkResult
	cited := map[string]bool{}
	for _, id := range in.Cited {
		cited[id] = true
	}
	// The cap applies to offered items only, so a cited feedback is never
	// dropped for sorting after the cut.
	ids := dedupSorted(in.Cited)
	for _, id := range dedupSorted(in.Offered) {
		if len(ids) >= 50 {
			break
		}
		if !cited[id] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	if len(ids) == 0 {
		return res, nil
	}
	now := s.now()
	paths := nonNil(dedupSorted(in.AffectedPaths))
	digests := nonNil(dedupSorted(in.EvidenceDigests))
	sourceDigest := ""
	if sources := dedupSorted(in.SourceDigests); len(sources) > 0 {
		sum := sha256.Sum256([]byte("akf-feedback-source/v1\n" + strings.Join(sources, "\n")))
		sourceDigest = hex.EncodeToString(sum[:])
	}
	for _, id := range ids {
		locked, err := s.lockCurrent(ctx, tx, ws, id)
		if errors.Is(err, ErrNotFound) {
			res.Skipped++
			continue
		}
		if err != nil {
			return res, err
		}
		cur := locked.cur
		// Re-check under the lock: it may have expired or been dismissed since
		// the attempt selected it. It is then not linked.
		if !cur.Learnable(now) {
			res.Skipped++
			continue
		}
		disposition := DispositionConsidered
		if cited[id] {
			disposition = DispositionCited
			var clash bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM proposal_feedback_links WHERE workspace_id=$1 AND feedback_id::text=$2
				AND proposal_id::text<>$3 AND disposition='cited' AND (affected_paths && $4::text[] OR cardinality(affected_paths)=0 OR cardinality($4::text[])=0))`,
				ws, id, in.ProposalID, paths).Scan(&clash); err != nil {
				return res, err
			}
			if clash {
				disposition = DispositionDuplicate
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO proposal_feedback_links(workspace_id,proposal_id,feedback_id,attempt_id,gap_id,disposition,classification_seq,
			classifier_version,affected_paths,evidence_digests,created_at,updated_at)
			VALUES($1,$2,$3::uuid,NULLIF($4,'')::uuid,NULLIF($5,'')::uuid,$6,$7,$8,$9,$10,$11,$11)
			ON CONFLICT (workspace_id,proposal_id,feedback_id) DO NOTHING`,
			ws, in.ProposalID, id, in.AttemptID, in.GapID, string(disposition), cur.Seq, cur.Version, paths, digests, now)
		if err != nil {
			return res, err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		switch disposition {
		case DispositionCited:
			res.Cited++
			if sourceDigest != "" && cur.Authority != AuthoritySourceBacked {
				next := cur
				next.Authority, next.Classifier, next.Version = AuthoritySourceBacked, ClassifierValidator, ClassifierVersion
				next.EvidenceDigest, next.Reason, next.DecidedBy, next.ValidFrom = sourceDigest, "evidence-validator:grounded", "", cur.ValidFrom
				if _, err := s.appendClass(ctx, tx, ws, id, next); err != nil {
					return res, err
				}
			}
		case DispositionDuplicate:
			res.Duplicate++
		default:
			res.Considered++
		}
		if err := s.reconcile(ctx, tx, ws, id, now); err != nil {
			return res, err
		}
	}
	if res.Cited+res.Considered+res.Duplicate == 0 {
		return res, nil
	}
	_, err := audit.Append(ctx, tx, ws, audit.Event{Actor: "curator", Action: "feedback-linked", ObjectType: "proposal", ObjectID: in.ProposalID,
		Details: map[string]any{"cited": res.Cited, "considered": res.Considered, "duplicate": res.Duplicate, "skipped": res.Skipped}})
	if err != nil {
		return res, fmt.Errorf("audit feedback links: %w", err)
	}
	return res, nil
}

// DisposeTx records what became of a proposal's feedback. Merged marks only the
// cited links. Rejected and superseded release every open link. Terminal links
// are never rewritten, so a late signal cannot undo an earlier outcome. The
// feedback itself stays available: a rejected proposal consumes nothing.
func (s Store) DisposeTx(ctx context.Context, tx pgx.Tx, ws, proposalID string, to Disposition) (int, error) {
	var from []string
	switch to {
	case DispositionMerged:
		from = []string{string(DispositionCited)}
	case DispositionRejected, DispositionSuperseded:
		from = []string{string(DispositionCited), string(DispositionConsidered)}
	default:
		return 0, invalid(CodeInvalidDecision)
	}
	rows, err := tx.Query(ctx, `UPDATE proposal_feedback_links SET disposition=$3, updated_at=$5
		WHERE workspace_id=$1 AND proposal_id::text=$2 AND disposition = ANY($4::text[]) RETURNING feedback_id::text`,
		ws, proposalID, string(to), from, s.now())
	if err != nil {
		return 0, fmt.Errorf("dispose feedback links: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("dispose feedback links: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("dispose feedback links: %w", err)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := s.reconcile(ctx, tx, ws, id, s.now()); err != nil {
			return 0, err
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	_, err = audit.Append(ctx, tx, ws, audit.Event{Actor: "curator", Action: "feedback-" + string(to), ObjectType: "proposal", ObjectID: proposalID,
		Details: map[string]any{"links": len(ids)}})
	if err != nil {
		return len(ids), fmt.Errorf("audit feedback disposal: %w", err)
	}
	return len(ids), nil
}

// Dispose is DisposeTx in its own transaction.
func (s Store) Dispose(ctx context.Context, ws, proposalID string, to Disposition) (int, error) {
	if err := s.ready(); err != nil {
		return 0, err
	}
	n := 0
	err := s.DB.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		n, err = s.DisposeTx(ctx, tx, ws, proposalID, to)
		return err
	})
	if err != nil {
		return n, fmt.Errorf("dispose feedback: %w", err)
	}
	return n, nil
}

// LinkSummary is the disposition of each link of one proposal.
type LinkSummary struct {
	FeedbackID  string      `json:"feedback_id"`
	Disposition Disposition `json:"disposition"`
}

// LinksOfProposal lists a proposal's links in stable order.
func (s Store) LinksOfProposal(ctx context.Context, ws, proposalID string) ([]LinkSummary, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	var out []LinkSummary
	err := s.DB.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT feedback_id::text, disposition FROM proposal_feedback_links WHERE workspace_id=$1 AND proposal_id::text=$2
			ORDER BY feedback_id`, ws, proposalID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l LinkSummary
			var d string
			if err := rows.Scan(&l.FeedbackID, &d); err != nil {
				return err
			}
			l.Disposition = Disposition(d)
			out = append(out, l)
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("list proposal feedback links: %w", err)
	}
	return out, nil
}

// GateTx rechecks, at the moment a pull request would open, that every cited
// link is still learnable. A cited observation that expired or was dismissed
// since the proposal was prepared blocks the PR with ErrStaleFeedback, so an
// expired exception is never published through a long-lived proposal.
func (s Store) GateTx(ctx context.Context, tx pgx.Tx, ws, proposalID string) error {
	rows, err := tx.Query(ctx, `SELECT c.kind, c.scope, c.status, c.valid_from, c.valid_until FROM proposal_feedback_links l
		JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(l.workspace_id,l.feedback_id)
		WHERE l.workspace_id=$1 AND l.proposal_id::text=$2 AND l.disposition='cited'`, ws, proposalID)
	if err != nil {
		return fmt.Errorf("gate cited feedback: %w", err)
	}
	defer rows.Close()
	now := s.now()
	for rows.Next() {
		var kind, scope, status string
		var from time.Time
		var until *time.Time
		if err := rows.Scan(&kind, &scope, &status, &from, &until); err != nil {
			return err
		}
		c := Classification{Kind: Kind(kind), Scope: Scope(scope), Status: Status(status), ValidFrom: from, ValidUntil: until}
		if !c.Learnable(now) {
			return ErrStaleFeedback
		}
	}
	return rows.Err()
}

// ErrStaleFeedback means a cited observation is no longer usable.
var ErrStaleFeedback = errors.New("a cited feedback observation expired or was dismissed")
