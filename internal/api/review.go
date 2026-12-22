package api

import (
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/reviewview"
)

// review is a read-only view of gaps, proposals, evaluations, and evidence.
// It does not merge. GitHub remains the merge authority.
func (s *Server) review(w http.ResponseWriter, r *http.Request) {
	principal, reader, ok := s.reviewAccess(w, r)
	if !ok {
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
		{"proposals", func() (any, error) {
			rows, _, err := reader.Proposals(ctx, ws, experience.Cursor{}, reviewview.DefaultPage)
			return rows, err
		}},
		{"evaluations", func() (any, error) {
			rows, _, err := reader.Evaluations(ctx, ws, experience.Cursor{}, reviewview.DefaultPage)
			return rows, err
		}},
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
