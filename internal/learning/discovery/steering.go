package discovery

import (
	"context"
	"errors"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/steering"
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
		return 0, err
	}
	mined, ok := steering.Mine(spans)
	if !ok {
		return 0, nil
	}
	report := mined.Report(s.WorkspaceID)
	if err := domain.ValidateReport(report); err != nil {
		return 0, nil
	}
	var before int
	err = s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND client_event_id=$2`,
			s.WorkspaceID, report.ClientEventID).Scan(&before)
	})
	if err != nil {
		return 0, err
	}
	if before > 0 {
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
		return 0, err
	}
	if s.Starter != nil && gap.CanonicalID == "" {
		if err := s.Starter.StartInvestigation(ctx, gap.ID); err != nil {
			return 1, err
		}
	}
	return 1, nil
}

func (s *Service) steeringSpans(ctx context.Context) ([]steering.Span, error) {
	var out []steering.Span
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT run_id, span_id, correction_text FROM (
				SELECT coalesce(run_id,'') AS run_id, coalesce(span_id,'') AS span_id,
				       coalesce(correction_text,'') AS correction_text, received_at
				FROM experience_events
				WHERE workspace_id=$1 AND event_type='human.corrected'
				  AND coalesce(correction_text,'') <> ''
				  AND expires_at > now()
				ORDER BY received_at DESC
				LIMIT 32
			) recent
			ORDER BY received_at ASC`, s.WorkspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var span steering.Span
			if err := rows.Scan(&span.RunID, &span.ID, &span.Text); err != nil {
				return err
			}
			span.Role, span.Event = "human", "human.corrected"
			out = append(out, span)
		}
		return rows.Err()
	})
	return out, err
}
