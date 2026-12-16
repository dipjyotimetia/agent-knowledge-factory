package investigation

import (
	"context"
	"errors"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/jackc/pgx/v5"
)

// CuratorScope lists the observation ids one attempt may read. Experience ids
// come from learning candidates linked to the gap. Feedback ids are the
// attempt's reserved feedback. Neither is evidence.
func (s Store) CuratorScope(ctx context.Context, in Input) (experience, feedback []string, err error) {
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.load(ctx, tx, in, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT s.event_id::text FROM candidate_signals s
            JOIN candidate_gap_links l ON (l.workspace_id,l.candidate_id)=(s.workspace_id,s.candidate_id)
            WHERE l.workspace_id=$1 AND l.gap_id=$2 AND s.counted ORDER BY s.occurred_at,s.event_id LIMIT 20`, s.Workspace, in.GapID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			experience = append(experience, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT feedback_id::text FROM attempt_feedback WHERE workspace_id=$1 AND attempt_id=$2 ORDER BY feedback_id LIMIT 20`,
			s.Workspace, in.AttemptID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			feedback = append(feedback, id)
		}
		return rows.Err()
	})
	return experience, feedback, wrap("read curator scope", err)
}

// EvidenceSnapshots maps each attempt evidence id to its snapshot id.
func (s Store) EvidenceSnapshots(ctx context.Context, in Input) (map[string]string, error) {
	out := map[string]string{}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.load(ctx, tx, in, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT evidence_id,snapshot_id::text FROM attempt_evidence WHERE workspace_id=$1 AND attempt_id=$2`, s.Workspace, in.AttemptID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, snap string
			if err := rows.Scan(&id, &snap); err != nil {
				return err
			}
			out[id] = snap
		}
		return rows.Err()
	})
	return out, wrap("read evidence snapshots", err)
}

// ReadExperience returns a sanitised summary of one event linked to the gap.
// Correction text is never returned. An expired event is not found.
func (s Store) ReadExperience(ctx context.Context, in Input, id string) (curator.ExperienceView, error) {
	view := curator.ExperienceView{ID: id}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.load(ctx, tx, in, false); err != nil {
			return err
		}
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM candidate_signals s JOIN candidate_gap_links l
            ON (l.workspace_id,l.candidate_id)=(s.workspace_id,s.candidate_id)
            WHERE l.workspace_id=$1 AND l.gap_id=$2 AND s.event_id::text=$3)`, s.Workspace, in.GapID, id).Scan(&linked); err != nil {
			return err
		}
		if !linked {
			return curator.ErrDenied
		}
		ev, err := experience.SummarizeEvent(ctx, tx, s.Workspace, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return curator.ErrNotFound
		}
		if err != nil {
			return err
		}
		view.EventType, view.Outcome, view.TaskKind, view.ToolName, view.ErrorCode, view.HasCorrection =
			ev.EventType, ev.Outcome, ev.TaskKind, ev.ToolName, ev.ErrorCode, ev.HasCorrection
		view.KnowledgeURIs, err = experience.EventKnowledgeURIs(ctx, tx, s.Workspace, id, 10)
		return err
	})
	return view, wrap("read experience", err)
}

// ReadFeedback returns one feedback observation reserved for the attempt with
// its classification. Text that failed the injection screen or lost its content
// is never returned. The classification is metadata for the model's judgment:
// it is not evidence, and authority here is never a reason to skip a quote.
func (s Store) ReadFeedback(ctx context.Context, in Input, id string) (curator.FeedbackView, error) {
	view := curator.FeedbackView{ID: id}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := s.load(ctx, tx, in, false); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT f.knowledge_uri,f.revision,f.observation,c.kind,c.scope,c.authority,c.status
            FROM feedback f
            JOIN attempt_feedback a ON (a.workspace_id,a.feedback_id)=(f.workspace_id,f.id)
            JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
            WHERE a.workspace_id=$1 AND a.attempt_id=$2 AND f.id::text=$3 AND f.screen='clean' AND f.content_removed_at IS NULL
              AND c.status IN ('classified','linked')`, s.Workspace, in.AttemptID, id).
			Scan(&view.KnowledgeURI, &view.Revision, &view.Observation, &view.Kind, &view.Scope, &view.Authority, &view.Status)
		if errors.Is(err, pgx.ErrNoRows) {
			return curator.ErrDenied
		}
		return err
	})
	return view, wrap("read feedback", err)
}

// WithdrawnPaths lists the files of a release that must not reach a model:
// items that cite a source which is not shareable now (source connectors), items an
// operator withdrew and items whose scope is narrower than the workspace
// (knowledge lifecycle). The definition is index.WithdrawnPaths, the same one every read
// path uses. An item that is merely expired or stale stays readable, because
// the correction of it is the work a curator is asked to do. A release without
// links has no revoked source to list.
func (s Store) WithdrawnPaths(ctx context.Context, releaseID string) ([]string, error) {
	if releaseID == "" {
		return nil, nil
	}
	var out []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = index.WithdrawnPaths(ctx, tx, s.Workspace, releaseID)
		return err
	})
	return out, wrap("list withdrawn paths", err)
}
