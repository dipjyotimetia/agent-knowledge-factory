package experience

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// The functions in this file are the read API other packages use instead of
// writing SQL against experience_events, experience_knowledge_links and
// experience_run_summaries (ADR 0023 §4). Each takes the caller's transaction,
// which must already run under DB.WithWorkspace, and still filters by
// workspace: row-level security is defence in depth, not the only filter.

// RunCitesRevision reports whether the run is recorded for actor and its
// summary names revision as a knowledge revision it saw or as its active
// revision.
func RunCitesRevision(ctx context.Context, tx pgx.Tx, workspace, runID, actor, revision string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM experience_run_summaries WHERE workspace_id=$1 AND run_id=$2 AND actor_id=$3
		AND ($4 = ANY(knowledge_revisions) OR active_revision=$4))`, workspace, runID, actor, revision).Scan(&ok)
	return ok, err
}

// ForeignRun reports whether the run is recorded as owned by an actor other
// than actor. An unrecorded run is not foreign.
func ForeignRun(ctx context.Context, tx pgx.Tx, workspace, runID, actor string) (bool, error) {
	var foreign bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM experience_run_summaries WHERE workspace_id=$1 AND run_id=$2 AND actor_id<>$3)`,
		workspace, runID, actor).Scan(&foreign)
	return foreign, err
}

// RunOwners returns the owning actor of each recorded run among runIDs. A run
// without a summary is absent from the map.
func RunOwners(ctx context.Context, tx pgx.Tx, workspace string, runIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(runIDs) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT run_id, actor_id FROM experience_run_summaries WHERE workspace_id=$1 AND run_id = ANY($2::text[])`,
		workspace, runIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var run, actor string
		if err := rows.Scan(&run, &actor); err != nil {
			return nil, err
		}
		out[run] = actor
	}
	return out, rows.Err()
}

// Correction is the untrusted text of one human.corrected event.
type Correction struct {
	EventID string
	RunID   string
	SpanID  string // empty when the event has no span
	Text    string
}

// CorrectionsForEvents returns the human.corrected events among eventIDs that
// carry correction text and have not expired at now, newest received first
// (ties by id, descending), at most limit. Text is untrusted.
func CorrectionsForEvents(ctx context.Context, tx pgx.Tx, workspace string, eventIDs []string, now time.Time, limit int) ([]Correction, error) {
	if len(eventIDs) == 0 || limit <= 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT e.id::text, e.run_id, coalesce(e.span_id,''), e.correction_text
		FROM experience_events e
		WHERE e.workspace_id=$1 AND e.id::text = ANY($2::text[]) AND e.event_type='human.corrected'
		  AND coalesce(e.correction_text,'') <> ''
		  AND e.expires_at > $3
		ORDER BY e.received_at DESC, e.id DESC
		LIMIT $4`, workspace, eventIDs, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Correction
	for rows.Next() {
		var c Correction
		if err := rows.Scan(&c.EventID, &c.RunID, &c.SpanID, &c.Text); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// EventSummary is the sanitised view of one event: no correction text, only
// whether there is one. Optional fields are empty when absent.
type EventSummary struct {
	EventType     string
	Outcome       string
	TaskKind      string
	ToolName      string
	ErrorCode     string
	HasCorrection bool
}

// SummarizeEvent returns the sanitised summary of one event. It returns
// pgx.ErrNoRows when the workspace has no event with that id.
func SummarizeEvent(ctx context.Context, tx pgx.Tx, workspace, eventID string) (EventSummary, error) {
	var s EventSummary
	var outcome, task, tool, code *string
	err := tx.QueryRow(ctx, `SELECT event_type,outcome,task_kind,tool_name,error_code,correction_text IS NOT NULL FROM experience_events
            WHERE workspace_id=$1 AND id::text=$2`, workspace, eventID).Scan(&s.EventType, &outcome, &task, &tool, &code, &s.HasCorrection)
	if err != nil {
		return EventSummary{}, err
	}
	s.Outcome, s.TaskKind, s.ToolName, s.ErrorCode = deref(outcome), deref(task), deref(tool), deref(code)
	return s, nil
}

// EventKnowledgeURIs returns the knowledge URIs an event links to, in link
// order, at most limit.
func EventKnowledgeURIs(ctx context.Context, tx pgx.Tx, workspace, eventID string, limit int) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT knowledge_uri FROM experience_knowledge_links WHERE workspace_id=$1 AND event_id::text=$2 ORDER BY ordinal LIMIT $3`,
		workspace, eventID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			return nil, err
		}
		out = append(out, uri)
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
