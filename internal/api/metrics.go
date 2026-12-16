package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
)

// learningMetrics serves the learning metrics learning effectiveness report.
//
// It is read-only and bound to the caller's workspace: the workspace is the
// principal's, never a request field, and a caller of another workspace gets the
// answer for a missing object. Only a curator or a reviewer may read it. An
// agent may not, because an aggregate over every agent's runs would let it infer
// what other agents did. A cohort smaller than the configured size is shown
// with the status insufficient-data, and breakdown groups under it are
// suppressed. The route never fabricates a figure: a store that cannot answer
// is a 503, and a figure with no denominator is null.
func (s *Server) learningMetrics(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	result := "ok"
	defer func() {
		telemetry.LearningReports.Inc("api", result)
		if result == "ok" {
			telemetry.LearningReportSeconds.Observe(time.Since(started).Seconds(), "api")
		}
	}()
	principal, ok := s.principal(w, r)
	if !ok {
		result = "forbidden"
		return
	}
	if principal.Role != auth.RoleCurator && principal.Role != auth.RoleReviewer {
		result = "forbidden"
		writeCoded(w, http.StatusForbidden, "forbidden", "this credential may not read learning metrics")
		return
	}
	if s.metrics == nil {
		result = "unavailable"
		writeCoded(w, http.StatusServiceUnavailable, "metrics_unavailable", "learning metrics are not configured")
		return
	}
	if s.metrics.Workspace != principal.WorkspaceID {
		result = "forbidden"
		writeCoded(w, http.StatusNotFound, "not_found", "learning metrics not found")
		return
	}
	q := r.URL.Query()
	params, err := learningmetrics.ParseParams(q.Get("from"), q.Get("to"), q.Get("task_kind"), q.Get("release"), q.Get("breakdown"), s.metrics.Clock())
	if err != nil {
		result = "invalid"
		if bad, ok := errors.AsType[*learningmetrics.InvalidError](err); ok {
			writeCoded(w, http.StatusBadRequest, bad.Code, bad.Message)
			return
		}
		writeCoded(w, http.StatusBadRequest, "invalid_request", "the request is invalid")
		return
	}
	report, err := s.metrics.Compute(r.Context(), params)
	if err != nil {
		s.metricsError(w, r, err, &result)
		return
	}
	actor := principal.ActorID
	if actor == "" {
		actor = "role:" + principal.Role
	}
	if err := s.metrics.RecordAccess(r.Context(), actor, "api", "json", report); err != nil {
		s.metricsError(w, r, err, &result)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) metricsError(w http.ResponseWriter, r *http.Request, err error, result *string) {
	if bad, ok := errors.AsType[*learningmetrics.InvalidError](err); ok {
		*result = "invalid"
		writeCoded(w, http.StatusBadRequest, bad.Code, bad.Message)
		return
	}
	*result = "unavailable"
	if writeCancelled(w, err) {
		return
	}
	s.logError(r, "learning metrics", err)
	w.Header().Set("Retry-After", "5")
	writeCoded(w, http.StatusServiceUnavailable, "metrics_unavailable", "learning metrics are unavailable")
}
