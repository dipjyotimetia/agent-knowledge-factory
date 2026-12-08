package discovery

import (
	"context"
	"errors"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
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
		return 0, err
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
			return 0, err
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
		return 0, err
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
		// Clean, workspace-scoped, classified feedback on experience events,
		// keyed by the event it came from. An event can carry several.
		rows, err := tx.Query(ctx, `
			SELECT split_part(f.source_event_id,'#',1), c.kind, c.scope, c.status, c.valid_from, c.valid_until
			FROM feedback f
			JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
			WHERE f.workspace_id=$1 AND f.channel='experience'
			  AND f.screen='clean' AND f.content_removed_at IS NULL
			  AND c.scope='workspace' AND c.status IN ('classified','linked')`, s.WorkspaceID)
		if err != nil {
			return err
		}
		classes := map[string][]feedback.Classification{}
		var ids []string
		for rows.Next() {
			var id, kind, scope, status string
			var from time.Time
			var until *time.Time
			if err := rows.Scan(&id, &kind, &scope, &status, &from, &until); err != nil {
				rows.Close()
				return err
			}
			if _, ok := classes[id]; !ok {
				ids = append(ids, id)
			}
			classes[id] = append(classes[id], feedback.Classification{Kind: feedback.Kind(kind), Scope: feedback.Scope(scope), Status: feedback.Status(status), ValidFrom: from, ValidUntil: until})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		// The newest 256 (event, feedback) pairs. Every event returned has at
		// least one pair, so 256 events are enough.
		const window = 256
		events, err := experience.CorrectionsForEvents(ctx, tx, s.WorkspaceID, ids, now, window)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		pairs := 0
		for _, ev := range events {
			for _, c := range classes[ev.EventID] {
				if pairs == window || len(out) == 32 {
					return nil
				}
				pairs++
				if seen[ev.EventID] || !c.Learnable(now) || policy.InstructionLike(ev.Text) {
					continue
				}
				seen[ev.EventID] = true
				out = append(out, steering.Span{ID: ev.SpanID, RunID: ev.RunID, Text: ev.Text, Role: "human", Event: "human.corrected"})
			}
		}
		return nil
	})
	// Oldest first, as the miner reads them.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, err
}
