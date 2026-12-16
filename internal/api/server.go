// Package api is the internal HTTP control API.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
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
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ratelimit"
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

// Knowledge reads one approved item for GET /v1/knowledge. It is optional so
// health tests can construct a server without a database.
type Knowledge interface {
	Get(ctx context.Context, workspaceID, uri, revision string) (index.Item, error)
}

// Retrieval is the section retrieval surface: ranked search with release fields
// and bounded context assembly. The only implementation an HTTP server is
// given is retrieval.Public, which reads the active release of the caller's
// workspace and nothing else.
type Retrieval interface {
	Search(ctx context.Context, workspace string, req retrieval.SearchRequest) (retrieval.SearchResponse, error)
	Context(ctx context.Context, workspace string, req retrieval.ContextRequest) (retrieval.ContextBundle, error)
}

// Deps is everything the control API serves from. New copies it, and the
// server's dependencies cannot change afterwards: to serve with different
// ones, build another server. A nil optional dependency answers 503 on its
// routes, as each field says.
type Deps struct {
	// Logger receives internal failures. Nil uses slog.Default.
	Logger *slog.Logger
	// Ready is the database ping behind /readyz. Nil answers 503.
	Ready ReadyCheck
	// Workspaces loads the caller's workspace. Nil answers 503.
	Workspaces WorkspaceReader
	// Authn verifies the static tokens. With neither Authn nor Bearer the
	// server serves no /v1 route: they deny by default.
	Authn *auth.Authenticator
	// Bearer verifies OIDC access tokens on /v1 next to the static tokens.
	Bearer auth.BearerVerifier
	// Knowledge serves GET /v1/knowledge. Nil answers 503.
	Knowledge Knowledge
	// Retrieval serves ranked search and context assembly. Nil answers 503.
	Retrieval Retrieval
	// MCPStatus reports the remote MCP endpoint state in /readyz as
	// "disabled", "enabled" or "degraded". It carries no issuer or key
	// detail. Nil leaves the field out.
	MCPStatus func() string
	// TrustedProxies names the reverse proxies whose X-Forwarded-For the
	// webhook throttle believes (mcp.http.tls.trusted_proxies). Without it
	// every sender behind the proxy would share the proxy's bucket.
	TrustedProxies []netip.Prefix
	// RequestTimeout limits protected /v1 handlers. Zero leaves them
	// unbounded. Health, readiness and MCP are not wrapped.
	RequestTimeout time.Duration
	// ActorLimits bounds /v1 calls per authenticated actor. The zero value
	// turns both bounds off.
	ActorLimits ActorLimits
	// BoundWorkspace is the only workspace this process serves. A credential
	// for another workspace is refused. Empty means the process is not bound,
	// which is how tests still prove database isolation across workspaces.
	BoundWorkspace string
	// WebhookSecret verifies GitHub deliveries. Empty refuses every one.
	WebhookSecret string
	// ReviewWorkspace is the workspace whose reported gaps StartGap curates.
	// When Publication is nil and it is set, approval decisions from another
	// workspace are refused.
	ReviewWorkspace string
	// SourceEvents verifies per-source webhooks and enqueues a sync. Nil
	// answers 503. It is not behind the bearer middleware: the HMAC is the
	// credential.
	SourceEvents *sources.WebhookIngest
	// Publication requests releases. Nil answers 503 on the GitHub webhook.
	Publication *publication.Service
	// PublicationDisabled reports publication as disabled in /readyz.
	PublicationDisabled bool
	// Reviews signals reviewer decisions. Nil answers 503.
	Reviews ReviewSignaler
	// Gaps reads gaps. Nil answers 503.
	Gaps GapReader
	// GapIntake files gap reports. Nil answers 503.
	GapIntake *gaps.Service
	// StartGap begins curation for a reported gap. Nil skips orchestration.
	StartGap func(context.Context, string) error
	// NoCurator is local mode: a gap report says no investigation runs.
	NoCurator bool
	// DB backs the reviewer views. Nil answers 503.
	DB Querier
	// Experience is the experience ingestion service. Nil or disabled answers 503.
	Experience *experience.Service
	// Learning is the learning discovery candidate reader. Nil or disabled answers 503.
	Learning *discovery.Service
	// Feedback is the feedback classification store. Nil answers 503 feedback_unavailable.
	Feedback *feedback.Store
	// Replay is the execution replay read side of execution replay: receipts and summaries
	// of recorded comparisons. It holds no reader and cannot read knowledge.
	// Nil answers 503 execution_replay_unavailable.
	Replay *replay.Store
	// Metrics is the learning metrics learning effectiveness report. It is read-only and
	// bound to one workspace. Nil answers 503 metrics_unavailable.
	Metrics *learningmetrics.Service
	// Profile is the deployment profile: "", "retrieval" or "factory". The
	// retrieval profile refuses every write only a worker drains (both
	// webhooks and the routes in factoryOnlyRoutes) with 503
	// profile_disabled, and /readyz requires an active release. The factory
	// profile reports the backlog in /readyz. Empty changes nothing.
	Profile string
	// Backlog reads the queued work /readyz reports in the factory profile.
	// Nil reports "unknown".
	Backlog BacklogReader
	// Release reports whether the bound workspace has a servable release; the
	// retrieval profile is not ready without one. Nil is not ready there.
	Release ReleaseChecker
}

// Server is the control API. It does not hold an installer connection. Its
// dependencies are fixed by New.
type Server struct {
	log                 *slog.Logger
	ready               ReadyCheck
	spaces              WorkspaceReader
	authn               *auth.Authenticator
	knowledge           Knowledge
	retrieval           Retrieval
	mcpStatus           func() string
	trustedProxies      []netip.Prefix
	webhookSecret       string
	reviewWorkspace     string
	sourceEvents        *sources.WebhookIngest
	publication         *publication.Service
	publicationDisabled bool
	noCurator           bool
	reviews             ReviewSignaler
	gaps                GapReader
	gapIntake           *gaps.Service
	startGap            func(context.Context, string) error
	db                  Querier
	experience          *experience.Service
	learning            *discovery.Service
	feedback            *feedback.Store
	replay              *replay.Store
	requestTimeout      time.Duration
	metrics             *learningmetrics.Service
	boundWorkspace      string
	profile             string
	backlog             BacklogReader
	release             ReleaseChecker

	// bearer verifies OIDC access tokens next to the static tokens.
	bearer    auth.BearerVerifier
	rateLimit *ratelimit.Limiter
	inflight  *ratelimit.Gate
	now       func() time.Time
}

// New constructs the HTTP API from deps.
func New(deps Deps) *Server {
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		log:                 log,
		ready:               deps.Ready,
		spaces:              deps.Workspaces,
		authn:               deps.Authn,
		bearer:              deps.Bearer,
		knowledge:           deps.Knowledge,
		retrieval:           deps.Retrieval,
		mcpStatus:           deps.MCPStatus,
		trustedProxies:      slices.Clone(deps.TrustedProxies),
		requestTimeout:      deps.RequestTimeout,
		rateLimit:           deps.ActorLimits.Quota,
		inflight:            deps.ActorLimits.InFlight,
		boundWorkspace:      deps.BoundWorkspace,
		webhookSecret:       deps.WebhookSecret,
		reviewWorkspace:     deps.ReviewWorkspace,
		sourceEvents:        deps.SourceEvents,
		publication:         deps.Publication,
		publicationDisabled: deps.PublicationDisabled,
		reviews:             deps.Reviews,
		gaps:                deps.Gaps,
		gapIntake:           deps.GapIntake,
		startGap:            deps.StartGap,
		noCurator:           deps.NoCurator,
		db:                  deps.DB,
		experience:          deps.Experience,
		learning:            deps.Learning,
		feedback:            deps.Feedback,
		replay:              deps.Replay,
		metrics:             deps.Metrics,
		profile:             deps.Profile,
		backlog:             deps.Backlog,
		release:             deps.Release,
		now:                 time.Now,
	}
}

// Handler returns the public routes. Health stays unauthenticated so a
// process manager can probe it. Workspace reads require a bearer token.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)
	// The webhook routes are unauthenticated: they are rate limited per peer
	// before any body read, take the route-wide in-flight slot only around
	// database work, and each checks its signature itself. The GitHub route
	// has no per-peer in-flight cap: deliveries arrive in bursts from a few
	// GitHub addresses and are verified before they hold a shared slot.
	if s.profile == profileRetrieval {
		// Retrieval-only drains no publication queue and runs no source sync:
		// refuse deliveries before any body is read, so a sender sees a clear
		// failure instead of a 202 for work that never happens.
		refused := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeCoded(w, http.StatusServiceUnavailable, ProfileDisabledCode, "this deployment is retrieval-only; webhooks need the full factory")
		})
		mux.Handle("POST /v1/github/webhook", refused)
		mux.Handle("POST /v1/sources/{id}/events", refused)
	} else {
		mux.Handle("POST /v1/github/webhook", s.throttleWebhook("github", githubPeerInFlight, s.githubWebhook))
		mux.Handle("POST /v1/sources/{id}/events", s.throttleWebhook("source", webhookPeerInFlight, s.sourceWebhook))
	}
	protected := http.NewServeMux()
	// Every protected route is registered from one list, each behind its
	// role policy (routes.go). Add a route there, never here.
	for _, rt := range s.protectedRoutes() {
		protected.Handle(rt.pattern, s.enforce(rt.pattern, rt.handler))
	}
	// An authenticated request for a path or method that is not a route gets
	// the standard JSON error, not the mux's plain text.
	protected.Handle("/v1/", unmatched(protected))
	// Protected routes deny by default: a server built without an
	// authenticator serves no /v1 route rather than serving them open.
	routed := noteRoutes(protected)
	if s.authn != nil || s.bearer != nil {
		// limit sits inside the timeout wrapper: TimeoutHandler answers on
		// time but leaves the handler goroutine running, and the in-flight
		// slot must stay held until that goroutine actually finishes.
		guarded := s.limit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := auth.FromContext(r.Context()); ok && len(p.AuthzTags) > 0 {
				r = r.WithContext(postgres.WithAuthzTags(r.Context(), p.AuthzTags))
			}
			if p, ok := auth.FromContext(r.Context()); ok {
				// Reads are attributed in query_logs to the credential, never to
				// a request field.
				r = r.WithContext(audit.WithReader(r.Context(), audit.Reader{
					Actor: audit.ReaderActor(p.ActorID, p.Role), Role: p.Role, Client: "http"}))
			}
			routed.ServeHTTP(w, r)
		}))
		if s.requestTimeout > 0 {
			// noteRoutes sits inside the timeout wrapper too: TimeoutHandler
			// hands the mux a request copy, so only a note taken there sees
			// the pattern.
			guarded = withTimeout(guarded, s.requestTimeout)
		}
		authn := auth.RequestAuthenticator{Static: s.authn, Bearer: s.bearer, OnReject: func(reason string) {
			s.log.Info("oidc token rejected", "reason", reason)
		}}
		mux.Handle("/v1/", authn.Middleware(s.onlyBoundWorkspace(guarded)))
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
			if err := workspace.Allows(s.boundWorkspace, principal.WorkspaceID); err != nil {
				writeCoded(w, http.StatusForbidden, "workspace_refused", "this process serves a different workspace")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// withTimeout bounds a handler. A request that runs out of time gets the
// standard error shape (code timeout, a message and the request id) as JSON.
func withTimeout(next http.Handler, d time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(map[string]string{
			"code": "timeout", "message": "the request timed out", "request_id": responseRequestID(w),
		})
		// TimeoutHandler writes its body with the outer writer's headers. A
		// handler that finishes in time replaces the content type with its own.
		w.Header().Set("Content-Type", "application/json")
		http.TimeoutHandler(next, d, string(body)).ServeHTTP(w, r)
	})
}

// unmatched answers a /v1 request that matched no route: 405 with Allow when
// the path is a route for another method, else 404.
func unmatched(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var allow []string
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			if method == r.Method {
				continue
			}
			probe := r.Clone(r.Context())
			probe.Method = method
			if _, pattern := mux.Handler(probe); pattern != "" && pattern != "/v1/" {
				allow = append(allow, method)
			}
		}
		if len(allow) > 0 {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeError(w, http.StatusNotFound, "no such route")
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
		s.logError(r, "readiness", err)
		writeError(w, http.StatusServiceUnavailable, "database is not ready")
		return
	}
	body := map[string]any{"status": "ready"}
	if ok, reason := s.profileReady(ctx, body); !ok {
		writeError(w, http.StatusServiceUnavailable, reason)
		return
	}
	if s.publicationDisabled {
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
	if writeCancelled(w, err) {
		return
	}
	if err != nil {
		s.logError(r, "get workspace", err)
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

// writeError writes the one error shape of the API: code, message and
// request_id. The code is derived from the status, so every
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
