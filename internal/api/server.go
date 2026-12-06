// Package api is the internal HTTP control API.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	learningmetrics "github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workspace"
)

// ReadyCheck is the database ping used by /readyz.
type ReadyCheck interface {
	Ping(context.Context) error
}

// WorkspaceReader loads the caller's workspace. Implementations must scope the
// read to the authenticated workspace id.
type WorkspaceReader interface {
	GetWorkspace(ctx context.Context, id string) (postgres.Workspace, error)
}

// Knowledge is the published-search surface. It is optional so health tests
// can construct a server without a database.
type Knowledge interface {
	SearchRevision(ctx context.Context, workspaceID, query, itemType string, limit int, revision string) ([]index.Hit, error)
	Get(ctx context.Context, workspaceID, uri, revision string) (index.Item, error)
}

// Retrieval is the KF-34 retrieval surface: ranked search with release fields
// and bounded context assembly. The only implementation an HTTP server is
// given is retrieval.Public, which reads the active release of the caller's
// workspace and nothing else.
type Retrieval interface {
	Search(ctx context.Context, workspace string, req retrieval.SearchRequest) (retrieval.SearchResponse, error)
	Context(ctx context.Context, workspace string, req retrieval.ContextRequest) (retrieval.ContextBundle, error)
}

// Server is the control API. It does not hold an installer connection.
type Server struct {
	log             *slog.Logger
	ready           ReadyCheck
	spaces          WorkspaceReader
	authn           *auth.Authenticator
	knowledge       Knowledge
	retrieval       Retrieval
	mcpStatus       func() string
	WebhookSecret   string
	ReviewWorkspace string
	// SourceEvents verifies per-source webhooks and enqueues a sync. Nil
	// answers 503. It is not behind the bearer middleware: the HMAC is the
	// credential.
	SourceEvents        *sources.WebhookIngest
	Publication         *publication.Service
	PublicationDisabled bool
	Reviews             ReviewSignaler
	Gaps                GapReader
	GapIntake           *gaps.Service
	StartGap            func(context.Context, string) error
	DB                  Querier
	// Experience is the KF-26 ingestion service. Nil or disabled answers 503.
	Experience *experience.Service
	// Learning is the KF-27 candidate reader. Nil or disabled answers 503.
	Learning *discovery.Service
	// Feedback is the KF-29 store. Nil answers 503 feedback_unavailable.
	Feedback *feedback.Store
	// Replay is the KF-35 read side of execution replay: receipts and summaries
	// of recorded comparisons. It holds no reader and cannot read knowledge.
	// Nil answers 503 execution_replay_unavailable.
	Replay         *replay.Store
	requestTimeout time.Duration
	// Metrics is the KF-36 learning effectiveness report. It is read-only and
	// bound to one workspace. Nil answers 503 metrics_unavailable.
	Metrics *learningmetrics.Service
	// BoundWorkspace is the only workspace this process serves. A credential
	// for another workspace is refused. Empty means the process is not bound,
	// which is how tests still prove database isolation across workspaces.
	BoundWorkspace string
}

// New constructs the HTTP API.
func New(log *slog.Logger, ready ReadyCheck, spaces WorkspaceReader, authn *auth.Authenticator) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{log: log, ready: ready, spaces: spaces, authn: authn}
}

// SetKnowledge attaches published search. Call it before Handler.
func (s *Server) SetKnowledge(k Knowledge) {
	s.knowledge = k
}

// SetRetrieval attaches ranked search and context assembly. Call it before
// Handler. Without it the search route keeps its earlier behaviour and the
// context route answers 503.
func (s *Server) SetRetrieval(r Retrieval) {
	s.retrieval = r
}

// SetRequestTimeout limits protected /v1 handlers. Zero leaves them unbounded.
// Health, readiness and MCP are not wrapped.
func (s *Server) SetRequestTimeout(d time.Duration) {
	s.requestTimeout = d
}

// SetMCPStatus reports the remote MCP endpoint state in /readyz as "disabled",
// "enabled" or "degraded". It carries no issuer or key detail. Call it before
// Handler.
func (s *Server) SetMCPStatus(status func() string) {
	s.mcpStatus = status
}

// Handler returns the public routes. Health stays unauthenticated so a
// process manager can probe it. Workspace reads require a bearer token.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	mux.HandleFunc("POST /v1/github/webhook", s.githubWebhook)
	mux.HandleFunc("POST /v1/sources/{id}/events", s.sourceWebhook)
	protected := http.NewServeMux()
	protected.HandleFunc("GET /v1/workspace", s.getWorkspace)
	protected.HandleFunc("GET /v1/search", s.search)
	protected.HandleFunc("GET /v1/knowledge", s.getKnowledge)
	protected.HandleFunc("POST /v1/context", s.context)
	protected.HandleFunc("GET /v1/gaps", s.listGaps)
	protected.HandleFunc("POST /v1/gaps", s.reportGap)
	protected.HandleFunc("GET /v1/gaps/{id}", s.showGap)
	protected.HandleFunc("POST /v1/gaps/{id}/approval", s.decideGap)
	protected.HandleFunc("GET /v1/proposals", s.listProposals)
	protected.HandleFunc("GET /v1/evaluations", s.listEvaluations)
	protected.HandleFunc("GET /v1/evaluations/executions", s.listExecutions)
	protected.HandleFunc("GET /v1/evaluations/executions/{id}", s.showExecution)
	protected.HandleFunc("GET /v1/metrics/learning", s.learningMetrics)
	protected.HandleFunc("GET /v1/review", s.review)
	protected.HandleFunc("POST /v1/experience/events", s.postExperienceEvents)
	protected.HandleFunc("GET /v1/experience/runs", s.listExperienceRuns)
	protected.HandleFunc("GET /v1/experience/runs/{run_id}", s.showExperienceRun)
	protected.HandleFunc("GET /v1/experience/stats", s.experienceStats)
	protected.HandleFunc("POST /v1/feedback", s.postFeedback)
	protected.HandleFunc("GET /v1/feedback", s.listFeedback)
	protected.HandleFunc("GET /v1/feedback/{id}", s.showFeedback)
	protected.HandleFunc("POST /v1/feedback/{id}/classification", s.classifyFeedback)
	protected.HandleFunc("POST /v1/feedback/{id}/dismissal", s.dismissFeedback)
	protected.HandleFunc("GET /v1/learning-candidates", s.listLearningCandidates)
	protected.HandleFunc("GET /v1/learning-candidates/{id}", s.showLearningCandidate)
	// Protected routes deny by default: a server built without an
	// authenticator serves no /v1 route rather than serving them open.
	guarded := noteRoutes(protected)
	if s.requestTimeout > 0 {
		// noteRoutes sits inside the timeout wrapper: TimeoutHandler hands the
		// mux a request copy, so only a note taken there sees the pattern.
		guarded = http.TimeoutHandler(guarded, s.requestTimeout, `{"code":"timeout"}`)
	}
	if s.authn != nil {
		mux.Handle("/v1/", s.authn.Middleware(s.onlyBoundWorkspace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := auth.FromContext(r.Context()); ok && len(p.AuthzTags) > 0 {
				r = r.WithContext(postgres.WithAuthzTags(r.Context(), p.AuthzTags))
			}
			guarded.ServeHTTP(w, r)
		}))))
	} else {
		mux.Handle("/v1/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeCoded(w, http.StatusUnauthorized, "unauthenticated", "authentication required")
		}))
	}
	return noteRoutes(mux)
}

func (s *Server) onlyBoundWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.FromContext(r.Context())
		if ok {
			if err := workspace.Allows(s.BoundWorkspace, principal.WorkspaceID); err != nil {
				writeCoded(w, http.StatusForbidden, "workspace_refused", "this process serves a different workspace")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func noteRoutes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		noteRoute(r)
	})
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"version": buildinfo.Version,
	})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	if s.ready == nil {
		writeError(w, http.StatusServiceUnavailable, "database is not configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.ready.Ping(ctx); err != nil {
		s.log.Error("readiness", "err", err)
		writeError(w, http.StatusServiceUnavailable, "database is not ready")
		return
	}
	body := map[string]string{"status": "ready"}
	if s.PublicationDisabled {
		body["publication"] = "disabled"
	}
	if s.mcpStatus != nil {
		body["mcp"] = s.mcpStatus()
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) getWorkspace(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if err := auth.RequireWorkspace(principal, r.URL.Query().Get("workspace_id")); err != nil {
		writeError(w, http.StatusForbidden, "workspace does not match credential")
		return
	}
	if s.spaces == nil {
		writeError(w, http.StatusServiceUnavailable, "workspace store is not configured")
		return
	}
	ws, err := s.spaces.GetWorkspace(r.Context(), principal.WorkspaceID)
	if errors.Is(err, postgres.ErrNotFound) {
		writeError(w, http.StatusNotFound, "workspace is not initialized")
		return
	}
	if err != nil {
		s.log.Error("get workspace", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workspace_id":   ws.ID,
		"display_name":   ws.DisplayName,
		"knowledge_repo": ws.KnowledgeRepo,
		"published_sha":  ws.PublishedSHA,
		"retention_days": ws.RetentionDays,
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeError writes the one error shape of the API: code, message,
// request_id and the legacy error field (equal to message) that clients older
// than the coded shape read. The code is derived from the status, so every
// caller answers with a stable machine code without naming one.
func writeError(w http.ResponseWriter, status int, message string) {
	writeCoded(w, status, codeForStatus(status), message)
}

// codeForStatus names a status for a caller that gave no code. sdk/go/akf
// codeFromStatus uses the same names.
func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request"
	case http.StatusUnauthorized:
		return "unauthenticated"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "payload_too_large"
	case http.StatusUnsupportedMediaType:
		return "unsupported_media_type"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusInternalServerError:
		return "internal_error"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "unavailable"
	}
	if status >= 500 {
		return "server_error"
	}
	return "error"
}
