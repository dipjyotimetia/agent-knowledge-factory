package discovery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/steering"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/jackc/pgx/v5"
)

// MineSteering turns recent sanitised human corrections into one skill-proposal
// gap. The quote stays in the gap and the suggested skill. It is not served.
// A repeated transcript files nothing new. A secret span never becomes a gap.
func (s *Service) MineSteering(ctx context.Context) (int, error) {
	if s == nil || s.DB == nil || s.Gaps == nil || s.WorkspaceID == "" {
		return 0, nil
	}
	spans, err := s.steeringSpans(ctx)
	if err != nil {
		return 0, fmt.Errorf("read steering spans: %w", err)
	}
	// Newest first, so an old filed instruction never hides a newer one.
	candidates := steering.MineAll(reverseSpans(spans))
	var mined steering.Result
	var report domain.GapReport
	found := false
	for _, cand := range candidates {
		rep := cand.Report(s.WorkspaceID)
		if err := domain.ValidateReport(rep); err != nil {
			continue
		}
		var before int
		err = s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND client_event_id=$2`,
				s.WorkspaceID, rep.ClientEventID).Scan(&before)
		})
		if err != nil {
			return 0, fmt.Errorf("count steering gaps: %w", err)
		}
		if before > 0 {
			continue
		}
		mined, report, found = cand, rep, true
		break
	}
	if !found {
		return 0, nil
	}
	principal := auth.Principal{WorkspaceID: s.WorkspaceID, ActorID: domain.DetectorActor}
	gap, err := s.Gaps.ReportRecurrence(ctx, report, principal, "")
	if err != nil {
		if errors.Is(err, gaps.ErrSecret) {
			return 0, nil
		}
		return 0, err
	}
	err = s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
			Actor: GapActor, Action: "human-steering-proposed", ObjectType: "gap", ObjectID: gap.ID,
			Details: map[string]any{"dropped": mined.Dropped, "signoff": "human"},
		})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("audit steering gap: %w", err)
	}
	if s.Starter != nil && gap.CanonicalID == "" {
		if err := s.Starter.StartInvestigation(ctx, gap.ID); err != nil {
			return 1, err
		}
	}
	return 1, nil
}

func reverseSpans(in []steering.Span) []steering.Span {
	out := make([]steering.Span, len(in))
	for i, sp := range in {
		out[len(in)-1-i] = sp
	}
	return out
}

// steeringSpans returns the newest corrections that are learnable
// workspace-scoped feedback with a clean screen, oldest first. A personal,
// task or temporary correction, an unscreened or injection-suspected one, and
// text that reads as an instruction to a model never reach a skill proposal.
func (s *Service) steeringSpans(ctx context.Context) ([]steering.Span, error) {
	var out []steering.Span
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT e.id::text, e.run_id, coalesce(e.span_id,''), e.correction_text, c.kind, c.scope, c.status, c.valid_from, c.valid_until
			FROM experience_events e
			JOIN feedback f ON f.workspace_id=e.workspace_id AND f.channel='experience'
			     AND split_part(f.source_event_id,'#',1)=e.id::text
			JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
			WHERE e.workspace_id=$1 AND e.event_type='human.corrected'
			  AND coalesce(e.correction_text,'') <> ''
			  AND e.expires_at > $2
			  AND f.screen='clean' AND f.content_removed_at IS NULL
			  AND c.scope='workspace' AND c.status IN ('classified','linked')
			ORDER BY e.received_at DESC, e.id DESC
			LIMIT 256`, s.WorkspaceID, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		seen := map[string]bool{}
		for rows.Next() {
			var id, kind, scope, status string
			var from time.Time
			var until *time.Time
			var span steering.Span
			if err := rows.Scan(&id, &span.RunID, &span.ID, &span.Text, &kind, &scope, &status, &from, &until); err != nil {
				return err
			}
			c := feedback.Classification{Kind: feedback.Kind(kind), Scope: feedback.Scope(scope), Status: feedback.Status(status), ValidFrom: from, ValidUntil: until}
			if seen[id] || !c.Learnable(now) || policy.InstructionLike(span.Text) {
				continue
			}
			seen[id] = true
			span.Role, span.Event = "human", "human.corrected"
			out = append(out, span)
			if len(out) == 32 {
				break
			}
		}
		return rows.Err()
	})
	// Oldest first, as the miner reads them.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if err != nil {
		return out, fmt.Errorf("read steering spans: %w", err)
	}
	return out, nil
}
