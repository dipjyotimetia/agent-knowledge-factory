package api

import (
	"context"
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/reviewview"
	"github.com/jackc/pgx/v5"
)

// review is a read-only view of gaps, proposals, evaluations, and evidence.
// It does not merge. GitHub remains the merge authority.
func (s *Server) review(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if principal.Role != auth.RoleCurator && principal.Role != auth.RoleReviewer {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if s.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "database is not configured")
		return
	}
	// Gap summaries are agent text: the view carries the untrusted marker.
	view := map[string]any{"workspace_id": principal.WorkspaceID, "untrusted_content": true, "notice": domain.GapNotice}
	queries := []struct {
		key string
		sql string
	}{
		{"gaps", `SELECT id::text, state, summary FROM gap_reports WHERE workspace_id = $1 ORDER BY created_at DESC, id DESC LIMIT 50`},
		{"proposals", reviewview.ProposalsSQL},
		{"evaluations", reviewview.EvaluationsSQL},
		{"evidence", `SELECT id::text, classification, verification_state, location FROM evidence_links WHERE workspace_id = $1 ORDER BY created_at DESC, id DESC LIMIT 50`},
	}
	for _, query := range queries {
		rowsOut, err := s.reviewRows(r, principal.WorkspaceID, query.sql)
		if writeCancelled(w, err) {
			return
		}
		if err != nil {
			s.logError(r, "review view "+query.key, err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		view[query.key] = rowsOut
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) reviewRows(r *http.Request, workspaceID, sql string) ([]map[string]any, error) {
	var rowsOut []map[string]any
	err := s.DB.WithWorkspace(r.Context(), workspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql, workspaceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			values, err := rows.Values()
			if err != nil {
				return err
			}
			descs := rows.FieldDescriptions()
			item := map[string]any{}
			for i, desc := range descs {
				item[string(desc.Name)] = values[i]
			}
			rowsOut = append(rowsOut, item)
		}
		return rows.Err()
	})
	if rowsOut == nil {
		rowsOut = []map[string]any{}
	}
	return rowsOut, err
}
