package api

import (
	"errors"
	"io"
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
)

func (s *Server) sourceWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "body unreadable")
		return
	}
	if s.SourceEvents == nil || s.SourceEvents.DB == nil {
		writeError(w, http.StatusServiceUnavailable, "source_webhook_unavailable")
		return
	}
	result, err := s.SourceEvents.Accept(r.Context(), r.Header.Get("X-AKF-Workspace"), r.PathValue("id"),
		r.Header.Get("X-AKF-Timestamp"), r.Header.Get("X-AKF-Signature-256"), body)
	switch {
	case errors.Is(err, sources.ErrWebhookRejected):
		writeError(w, http.StatusUnauthorized, "signature rejected")
	case errors.Is(err, sources.ErrWebhookInvalid):
		writeError(w, http.StatusBadRequest, "event rejected")
	case err != nil:
		writeError(w, http.StatusServiceUnavailable, "source webhook unavailable")
	case result.Status == "duplicate":
		writeJSON(w, http.StatusOK, map[string]string{"status": "duplicate"})
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted", "id": result.ID})
	}
}
