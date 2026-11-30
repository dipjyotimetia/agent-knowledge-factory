package investigation

import (
	"context"
	"errors"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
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
	return experience, feedback, err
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
	return out, err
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
		var outcome, task, tool, code *string
		var correction bool
		err := tx.QueryRow(ctx, `SELECT event_type,outcome,task_kind,tool_name,error_code,correction_text IS NOT NULL FROM experience_events
            WHERE workspace_id=$1 AND id::text=$2`, s.Workspace, id).Scan(&view.EventType, &outcome, &task, &tool, &code, &correction)
		if errors.Is(err, pgx.ErrNoRows) {
			return curator.ErrNotFound
		}
		if err != nil {
			return err
		}
		view.Outcome, view.TaskKind, view.ToolName, view.ErrorCode, view.HasCorrection = deref(outcome), deref(task), deref(tool), deref(code), correction
		rows, err := tx.Query(ctx, `SELECT knowledge_uri FROM experience_knowledge_links WHERE workspace_id=$1 AND event_id::text=$2 ORDER BY ordinal LIMIT 10`, s.Workspace, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var uri string
			if err := rows.Scan(&uri); err != nil {
				return err
			}
			view.KnowledgeURIs = append(view.KnowledgeURIs, uri)
		}
		return rows.Err()
	})
	return view, err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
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
	return view, err
}

// WithdrawnPaths lists the files of a release that must not reach a model: items
// that cite a source which is not shareable now (KF-31), items an operator
// withdrew and items whose scope is narrower than the workspace (KF-33). An item
// that is merely expired or stale stays readable, because the correction of it
// is the work a curator is asked to do. The
// curator never reads them, so a revoked source cannot reach a model through
// the pinned tree either (KF-31). A release without links has none to list.
func (s Store) WithdrawnPaths(ctx context.Context, releaseID string) ([]string, error) {
	if releaseID == "" {
		return nil, nil
	}
	var out []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT ki.path FROM knowledge_releases r
			JOIN knowledge_items ki ON ki.workspace_id=r.workspace_id AND ki.git_sha=r.git_sha
			WHERE r.workspace_id=$1 AND r.id=$2::uuid AND (EXISTS (
			  SELECT 1 FROM knowledge_source_links l WHERE l.workspace_id=r.workspace_id AND l.release_id=r.id AND l.knowledge_uri=ki.uri
			  AND NOT (l.link_state='active' AND source_access_allowed(l.workspace_id,l.source_id,l.location)))
			  OR knowledge_withdrawn(ki.workspace_id,ki.uri,ki.title,ki.description,ki.body,true)
			  OR coalesce(ki.metadata->'lifecycle'->>'scope','workspace') <> 'workspace') ORDER BY ki.path`, s.Workspace, releaseID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var path string
			if err := rows.Scan(&path); err != nil {
				return err
			}
			out = append(out, path)
		}
		return rows.Err()
	})
	return out, err
}
