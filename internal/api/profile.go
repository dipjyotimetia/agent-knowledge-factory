package api

import (
	"context"
	"net/http"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// Deployment profiles as /readyz names them. They mirror config.Profile*;
// this package does not import config.
const (
	profileRetrieval = "retrieval"
	profileFactory   = "factory"
)

// ProfileDisabledCode is the error code of a route the retrieval-only profile
// refuses. It is not transient: a retry fails the same way until the
// deployment runs the full factory. sdk/go/akf treats it like
// experience_disabled.
const ProfileDisabledCode = "profile_disabled"

// ReleaseChecker reports whether the workspace has a release reads would
// serve now. index.PublishedReader implements it with the reads' own
// predicate.
type ReleaseChecker interface {
	Servable(ctx context.Context, workspaceID string) (bool, error)
}

// BacklogReader reports the queued work only a worker drains.
type BacklogReader interface {
	Backlog(ctx context.Context, workspaceID string) (postgres.Backlog, error)
}

// factoryOnlyRoutes are the protected routes that write work only the full
// factory completes: intake and feedback are drained by the worker, and a
// reviewer decision is a Temporal signal. The retrieval-only profile refuses
// them rather than accept work that never drains. Reads stay open.
var factoryOnlyRoutes = map[string]bool{
	"POST /v1/gaps":                         true,
	"POST /v1/gaps/{id}/decision":           true,
	"POST /v1/experience/events":            true,
	"POST /v1/feedback":                     true,
	"POST /v1/feedback/{id}/classification": true,
	"POST /v1/feedback/{id}/dismissal":      true,
}

// refuseInProfile answers a route the retrieval-only profile does not serve.
// Experience ingestion answers its own disabled code, which the SDK already
// treats as final.
func refuseInProfile(w http.ResponseWriter, pattern string) {
	if pattern == "POST /v1/experience/events" {
		writeCoded(w, http.StatusServiceUnavailable, "experience_disabled", "experience ingestion is not enabled")
		return
	}
	writeCoded(w, http.StatusServiceUnavailable, ProfileDisabledCode, "this deployment is retrieval-only; the route needs the full factory")
}

// profileReady adds the profile's own readiness signals to body. A
// retrieval-only process is not ready until the workspace has an active
// release: it serves nothing else. A full factory process is ready on the
// database alone, because intake persists while Temporal or the worker is
// away; the backlog is reported beside readiness, not as part of it.
func (s *Server) profileReady(ctx context.Context, body map[string]any) (ready bool, reason string) {
	switch s.profile {
	case profileRetrieval:
		body["profile"] = profileRetrieval
		if s.release == nil || s.boundWorkspace == "" {
			return false, "workspace is not configured"
		}
		ok, err := s.release.Servable(ctx, s.boundWorkspace)
		if err != nil {
			s.log.Warn("readiness release", "err", err)
			return false, "the active release could not be read"
		}
		if !ok {
			return false, "no release is servable; retrieval-only serves approved releases only"
		}
		body["release"] = "active"
		body["intake"] = "disabled"
	case profileFactory:
		body["profile"] = profileFactory
		body["intake"] = "enabled"
		if s.reviews == nil {
			body["review"] = "disabled"
		}
		body["processing"] = s.processing(ctx)
	}
	return true, ""
}

// processing summarizes the worker's backlog. Failing to read it does not
// make the process unready: it reports "unknown" instead.
func (s *Server) processing(ctx context.Context) any {
	if s.backlog == nil || s.boundWorkspace == "" {
		return "unknown"
	}
	b, err := s.backlog.Backlog(ctx, s.boundWorkspace)
	if err != nil {
		s.log.Warn("readiness backlog", "err", err)
		return "unknown"
	}
	state := "idle"
	if b.QueuedInvestigations > 0 || b.PendingPublications > 0 || b.PendingSourceSyncs > 0 {
		state = "queued"
	}
	return map[string]any{
		"state":                        state,
		"queued_investigations":        b.QueuedInvestigations,
		"oldest_investigation_seconds": int64(b.OldestInvestigation.Seconds()),
		"pending_publications":         b.PendingPublications,
		"oldest_publication_seconds":   int64(b.OldestPublication.Seconds()),
		"pending_source_syncs":         b.PendingSourceSyncs,
		"oldest_source_sync_seconds":   int64(b.OldestSourceSync.Seconds()),
		"count_cap":                    b.CountCap,
	}
}
