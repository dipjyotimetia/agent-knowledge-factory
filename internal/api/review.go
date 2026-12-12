package api

import (
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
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
	reader := s.reviewReader()
	if reader == nil {
		writeError(w, http.StatusServiceUnavailable, "database is not configured")
		return
	}
	ctx, ws := r.Context(), principal.WorkspaceID
	// Gap summaries are agent text: the view carries the untrusted marker.
	view := map[string]any{"workspace_id": ws, "untrusted_content": true, "notice": domain.GapNotice}
	sections := []struct {
		key  string
		load func() (any, error)
	}{
		{"gaps", func() (any, error) { return reader.Gaps(ctx, ws) }},
		{"proposals", func() (any, error) { return reader.Proposals(ctx, ws) }},
		{"evaluations", func() (any, error) { return reader.Evaluations(ctx, ws) }},
		{"evidence", func() (any, error) { return reader.Evidence(ctx, ws) }},
	}
	for _, section := range sections {
		rows, err := section.load()
		if writeCancelled(w, err) {
			return
		}
		if err != nil {
			s.logError(r, "review view "+section.key, err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		view[section.key] = rows
	}
	writeJSON(w, http.StatusOK, view)
}
