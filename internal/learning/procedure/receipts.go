package procedure

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Statuses of a synthesis receipt.
const (
	ReceiptPending   = "pending"
	ReceiptAbstained = "abstained"
	ReceiptProposed  = "proposed"
	ReceiptRejected  = "rejected"
	ReceiptMerged    = "merged"
)

// receiptActor is the synthetic identity that writes receipts.
const receiptActor = "procedure-mining"

var receiptNamespace = uuid.MustParse("6f1c1d0e-30aa-4c3e-9a55-4b0a0d0c3030")

func receiptID(workspace, candidate string) string {
	return uuid.NewSHA1(receiptNamespace, []byte(workspace+"/"+candidate)).String()
}

func loadReceipt(ctx context.Context, tx pgx.Tx, workspace, candidate string) (*Receipt, error) {
	var r Receipt
	var gap, proposal *string
	err := tx.QueryRow(ctx, `SELECT id::text, gap_id::text, proposal_id::text, status, decision, target_paths, support_runs, counterexamples,
		effectiveness, recurrence_count, last_recurrence_at, created_at, updated_at
		FROM procedure_synthesis_receipts WHERE workspace_id=$1 AND candidate_id=$2`, workspace, candidate).
		Scan(&r.ID, &gap, &proposal, &r.Status, &r.Decision, &r.TargetPaths, &r.SupportRuns, &r.Counterexamples,
			&r.Effectiveness, &r.Recurrences, &r.LastRecurrence, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if gap != nil {
		r.GapID = *gap
	}
	if proposal != nil {
		r.ProposalID = *proposal
	}
	if r.TargetPaths == nil {
		r.TargetPaths = []string{}
	}
	r.CreatedAt, r.UpdatedAt = r.CreatedAt.UTC(), r.UpdatedAt.UTC()
	return &r, nil
}

// SyncResult counts what one SyncReceipts call changed.
type SyncResult struct {
	Created int
	Updated int
}

// SyncReceipts derives the synthesis receipt of every linked procedure
// candidate from the gap, its proposal and the merge state. The receipt is
// never the source of truth: it is rebuilt from those rows, so calling it again
// changes nothing, and a worker that died between a merge and the next scan
// loses nothing. A merged receipt counts later counterexamples of the same
// pattern as recurrences. Effectiveness stays unmeasured until replay
// evaluation exists.
func (s Store) SyncReceipts(ctx context.Context, now time.Time) (SyncResult, error) {
	var res SyncResult
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		res = SyncResult{}
		// Keyset pages over every linked candidate, so none past the first page
		// is starved of a receipt or a recurrence update.
		cursorAt, cursorID := time.Unix(0, 0).UTC(), "00000000-0000-0000-0000-000000000000"
		for {
			n, nextAt, nextID, err := s.syncReceiptPage(ctx, tx, now, cursorAt, cursorID, &res)
			if err != nil {
				return err
			}
			if n < receiptPageSize {
				return nil
			}
			cursorAt, cursorID = nextAt, nextID
		}
	})
	if err != nil {
		// Nothing was committed, so nothing was created or updated.
		return SyncResult{}, fmt.Errorf("sync procedure receipts: %w", err)
	}
	return res, nil
}

// receiptPageSize is the keyset page of SyncReceipts. A test lowers it
// (export_test.go); it is passed to the query as a parameter.
var receiptPageSize = 200

func (s Store) syncReceiptPage(ctx context.Context, tx pgx.Tx, now, cursorAt time.Time, cursorID string, res *SyncResult) (int, time.Time, string, error) {
	{
		rows, err := tx.Query(ctx, `SELECT pc.candidate_id::text, l.created_at, coalesce(g.canonical_gap_id, g.id)::text, coalesce(g.state,''), pc.signature,
				pc.support_runs, pc.counterexamples,
				coalesce(p.id::text,''), coalesce(p.decision,''), coalesce(p.approval_status,''), coalesce(p.target_paths, '{}'),
				coalesce((SELECT array_agg(DISTINCT e->>'digest') FROM jsonb_array_elements(coalesce(p.source_revisions,'[]'::jsonb)) e
					WHERE e->>'digest' IS NOT NULL), '{}')
			FROM candidate_gap_links l
			JOIN procedure_candidates pc ON (pc.workspace_id,pc.candidate_id)=(l.workspace_id,l.candidate_id)
			JOIN gap_reports g ON (g.workspace_id,g.id)=(l.workspace_id,l.gap_id)
			LEFT JOIN LATERAL (SELECT * FROM proposals x WHERE x.workspace_id=l.workspace_id
				AND x.gap_ids @> ARRAY[coalesce(g.canonical_gap_id, g.id)] ORDER BY x.updated_at DESC, x.id LIMIT 1) p ON true
			WHERE l.workspace_id=$1 AND l.gap_id IS NOT NULL AND (l.created_at, l.candidate_id) > ($2, $3::uuid)
			ORDER BY l.created_at, l.candidate_id LIMIT $4`, s.Workspace, cursorAt, cursorID, receiptPageSize)
		if err != nil {
			return 0, cursorAt, cursorID, err
		}
		type item struct {
			createdAt                           time.Time
			candidate, gap, gapState, signature string
			support, counter                    int
			proposal, decision, approval        string
			paths, digests                      []string
		}
		var items []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.candidate, &it.createdAt, &it.gap, &it.gapState, &it.signature, &it.support, &it.counter,
				&it.proposal, &it.decision, &it.approval, &it.paths, &it.digests); err != nil {
				rows.Close()
				return 0, cursorAt, cursorID, err
			}
			items = append(items, it)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, cursorAt, cursorID, err
		}
		for _, it := range items {
			status := receiptStatus(it.gapState, it.decision, it.approval)
			existing, err := loadReceipt(ctx, tx, s.Workspace, it.candidate)
			if err != nil {
				return 0, cursorAt, cursorID, err
			}
			if existing != nil && existing.Status == ReceiptMerged && status != ReceiptMerged {
				// A merge is final for the receipt. Later state never rewrites it.
				status = ReceiptMerged
			}
			if existing != nil && existing.Status == status && existing.ProposalID == it.proposal && existing.SupportRuns == it.support &&
				existing.Counterexamples == it.counter {
				if err := s.recount(ctx, tx, it.candidate, it.signature); err != nil {
					return 0, cursorAt, cursorID, err
				}
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO procedure_synthesis_receipts(workspace_id,id,candidate_id,gap_id,proposal_id,status,decision,target_paths,
					support_runs,counterexamples,source_digests,merged_at,created_at,updated_at)
				VALUES($1,$2,$3,$4,NULLIF($5,'')::uuid,$6,$7,$8,$9,$10,$11,CASE WHEN $6='merged' THEN $12::timestamptz END,$12,$12)
				ON CONFLICT (workspace_id,candidate_id) DO UPDATE SET gap_id=EXCLUDED.gap_id,
					proposal_id=coalesce(EXCLUDED.proposal_id, procedure_synthesis_receipts.proposal_id),
					status=EXCLUDED.status, decision=CASE WHEN EXCLUDED.decision='' THEN procedure_synthesis_receipts.decision ELSE EXCLUDED.decision END,
					target_paths=EXCLUDED.target_paths, source_digests=EXCLUDED.source_digests,
					merged_at=CASE WHEN EXCLUDED.status='merged' AND procedure_synthesis_receipts.merged_at IS NULL THEN $12 ELSE procedure_synthesis_receipts.merged_at END,
					updated_at=$12`,
				s.Workspace, receiptID(s.Workspace, it.candidate), it.candidate, it.gap, it.proposal, status, it.decision, it.paths,
				it.support, it.counter, it.digests, now.UTC()); err != nil {
				return 0, cursorAt, cursorID, err
			}
			if existing == nil {
				res.Created++
			} else {
				res.Updated++
			}
			if _, err := audit.Append(ctx, tx, s.Workspace, audit.Event{
				Actor: receiptActor, Action: "procedure-synthesis-" + status, ObjectType: "learning_candidate", ObjectID: it.candidate,
				Details: map[string]any{"decision": it.decision, "support_runs": it.support, "counterexamples": it.counter},
			}); err != nil {
				return 0, cursorAt, cursorID, err
			}
			if err := s.recount(ctx, tx, it.candidate, it.signature); err != nil {
				return 0, cursorAt, cursorID, err
			}
		}
		if len(items) == 0 {
			return 0, cursorAt, cursorID, nil
		}
		last := items[len(items)-1]
		return len(items), last.createdAt, last.candidate, nil
	}
}

// recount sets the recurrence of a merged receipt: counterexamples of the same
// pattern observed after the merge.
func (s Store) recount(ctx context.Context, tx pgx.Tx, candidate, signature string) error {
	_, err := tx.Exec(ctx, `UPDATE procedure_synthesis_receipts r SET recurrence_count=x.n, last_recurrence_at=x.at
		FROM (SELECT count(*) n, max(l.observed_at) at FROM procedure_run_links l JOIN procedure_synthesis_receipts q
			ON q.workspace_id=l.workspace_id AND q.candidate_id=$2
			WHERE l.workspace_id=$1 AND l.signature=$3 AND l.role='counterexample' AND q.merged_at IS NOT NULL AND l.observed_at > q.merged_at) x
		WHERE r.workspace_id=$1 AND r.candidate_id=$2 AND r.status='merged'
		AND (r.recurrence_count IS DISTINCT FROM x.n OR r.last_recurrence_at IS DISTINCT FROM x.at)`, s.Workspace, candidate, signature)
	return err
}

// receiptStatus maps gap and proposal state onto a receipt status.
func receiptStatus(gapState, decision, approval string) string {
	switch approval {
	case "merged":
		return ReceiptMerged
	case "rejected":
		return ReceiptRejected
	}
	switch decision {
	case "update", "create-skill":
		return ReceiptProposed
	case "no-change", "escalate", "insufficient-evidence":
		return ReceiptAbstained
	}
	switch gapState {
	case "insufficient-evidence", "failed", "cancelled":
		return ReceiptAbstained
	case "rejected":
		return ReceiptRejected
	}
	return ReceiptPending
}
