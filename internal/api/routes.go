package api

import (
	"net/http"
	"slices"
	"strconv"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ratelimit"
)

// routePolicy is the role gate of one protected /v1 route. deny writes the
// refusal; it reproduces the handler's own refusal so the central gate does
// not change a response. Handlers keep their inline checks as a second line.
type routePolicy struct {
	roles []string
	deny  func(http.ResponseWriter, *http.Request)
}

var (
	everyRole          = auth.Roles()
	curatorOrReviewer  = []string{auth.RoleCurator, auth.RoleReviewer}
	agentOrCurator     = []string{auth.RoleAgent, auth.RoleCurator}
	onlyAgent          = []string{auth.RoleAgent}
	onlyCurator        = []string{auth.RoleCurator}
	onlyReviewer       = []string{auth.RoleReviewer}
	experienceDenied   = afterWorkspace(coded("this credential may not use experience ingestion"))
	feedbackDenied     = afterWorkspace(coded("this credential may not use this feedback route"))
	executionsDenied   = afterWorkspace(coded("this credential may not read execution evaluations"))
	learningDenied     = afterWorkspace(coded("this credential may not read learning candidates"))
	plainForbidden     = coded("forbidden")
	learningMetricDeny = func(w http.ResponseWriter, r *http.Request) {
		telemetry.LearningReports.Inc("api", "forbidden")
		afterWorkspace(coded("this credential may not read learning metrics"))(w, r)
	}
)

// routePolicies maps every protected /v1 route pattern to the roles that may
// call it. A route registered without an entry is refused for every role at
// runtime, and TestEveryProtectedRouteHasAPolicy fails.
//
// The GitHub and per-source webhooks are not here: they are not behind the
// bearer middleware, and their HMAC is the credential.
var routePolicies = map[string]routePolicy{
	"GET /v1/workspace":                     {roles: everyRole},
	"GET /v1/search":                        {roles: everyRole},
	"GET /v1/knowledge":                     {roles: everyRole},
	"POST /v1/context":                      {roles: everyRole},
	"GET /v1/gaps":                          {roles: everyRole},
	"POST /v1/gaps":                         {roles: agentOrCurator, deny: afterWorkspace(coded("gap intake requires an agent or curator credential"))},
	"GET /v1/gaps/{id}":                     {roles: everyRole},
	"POST /v1/gaps/{id}/approval":           {roles: curatorOrReviewer, deny: coded("reviewer or curator role required")},
	"GET /v1/proposals":                     {roles: curatorOrReviewer, deny: plainForbidden},
	"GET /v1/evaluations":                   {roles: curatorOrReviewer, deny: plainForbidden},
	"GET /v1/evaluations/executions":        {roles: curatorOrReviewer, deny: executionsDenied},
	"GET /v1/evaluations/executions/{id}":   {roles: curatorOrReviewer, deny: executionsDenied},
	"GET /v1/metrics/learning":              {roles: curatorOrReviewer, deny: learningMetricDeny},
	"GET /v1/review":                        {roles: curatorOrReviewer, deny: plainForbidden},
	"POST /v1/experience/events":            {roles: onlyAgent, deny: experienceDenied},
	"GET /v1/experience/runs":               {roles: agentOrCurator, deny: experienceDenied},
	"GET /v1/experience/runs/{run_id}":      {roles: agentOrCurator, deny: experienceDenied},
	"GET /v1/experience/stats":              {roles: onlyCurator, deny: experienceDenied},
	"POST /v1/feedback":                     {roles: everyRole},
	"GET /v1/feedback":                      {roles: curatorOrReviewer, deny: feedbackDenied},
	"GET /v1/feedback/{id}":                 {roles: everyRole},
	"POST /v1/feedback/{id}/classification": {roles: onlyReviewer, deny: feedbackDenied},
	"POST /v1/feedback/{id}/dismissal":      {roles: onlyReviewer, deny: feedbackDenied},
	"GET /v1/learning-candidates":           {roles: curatorOrReviewer, deny: learningDenied},
	"GET /v1/learning-candidates/{id}":      {roles: curatorOrReviewer, deny: learningDenied},
}

// protectedRoutes lists every route behind the bearer middleware. Handler
// registers exactly these, each through enforce.
func (s *Server) protectedRoutes() []struct {
	pattern string
	handler http.HandlerFunc
} {
	return []struct {
		pattern string
		handler http.HandlerFunc
	}{
		{"GET /v1/workspace", s.getWorkspace},
		{"GET /v1/search", s.search},
		{"GET /v1/knowledge", s.getKnowledge},
		{"POST /v1/context", s.context},
		{"GET /v1/gaps", s.listGaps},
		{"POST /v1/gaps", s.reportGap},
		{"GET /v1/gaps/{id}", s.showGap},
		{"POST /v1/gaps/{id}/approval", s.decideGap},
		{"GET /v1/proposals", s.listProposals},
		{"GET /v1/evaluations", s.listEvaluations},
		{"GET /v1/evaluations/executions", s.listExecutions},
		{"GET /v1/evaluations/executions/{id}", s.showExecution},
		{"GET /v1/metrics/learning", s.learningMetrics},
		{"GET /v1/review", s.review},
		{"POST /v1/experience/events", s.postExperienceEvents},
		{"GET /v1/experience/runs", s.listExperienceRuns},
		{"GET /v1/experience/runs/{run_id}", s.showExperienceRun},
		{"GET /v1/experience/stats", s.experienceStats},
		{"POST /v1/feedback", s.postFeedback},
		{"GET /v1/feedback", s.listFeedback},
		{"GET /v1/feedback/{id}", s.showFeedback},
		{"POST /v1/feedback/{id}/classification", s.classifyFeedback},
		{"POST /v1/feedback/{id}/dismissal", s.dismissFeedback},
		{"GET /v1/learning-candidates", s.listLearningCandidates},
		{"GET /v1/learning-candidates/{id}", s.showLearningCandidate},
	}
}

// enforce wraps a protected handler with its route policy. A pattern with no
// policy refuses every caller.
func (s *Server) enforce(pattern string, next http.Handler) http.Handler {
	policy, ok := routePolicies[pattern]
	if !ok || len(policy.roles) == 0 {
		s.log.Error("protected route has no role policy; it is refused for every caller", "route", pattern)
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeCoded(w, http.StatusForbidden, "forbidden", "this route has no access policy")
		})
	}
	deny := policy.deny
	if deny == nil {
		deny = coded("this credential may not use this route")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.FromContext(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if !slices.Contains(policy.roles, principal.Role) {
			deny(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// coded refuses with 403 forbidden and a fixed message.
func coded(message string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeCoded(w, http.StatusForbidden, "forbidden", message)
	}
}

// afterWorkspace answers a workspace mismatch first, as handlers that call
// Server.principal before their role check do.
func afterWorkspace(deny func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, _ := auth.FromContext(r.Context())
		if err := auth.RequireWorkspace(principal, r.URL.Query().Get("workspace_id")); err != nil {
			writeError(w, http.StatusForbidden, "workspace does not match credential")
			return
		}
		deny(w, r)
	}
}

// SetRateLimit bounds /v1 calls per authenticated actor: perMinute requests
// a minute and concurrent requests in flight. Zero for both turns it off.
// Call it before Handler.
func (s *Server) SetRateLimit(perMinute, concurrent int) {
	s.rateLimit, s.inflight = nil, nil
	if perMinute > 0 {
		s.rateLimit = ratelimit.NewLimiter(perMinute, s.now)
	}
	if concurrent > 0 {
		s.inflight = ratelimit.NewGate(concurrent)
	}
}

// ActorLimits returns the /v1 per-actor quota and in-flight bound, either nil
// when off. factoryd hands them to the remote MCP endpoint so one actor has one
// budget across both surfaces. The key is auth.Principal.RateKey.
func (s *Server) ActorLimits() (*ratelimit.Limiter, *ratelimit.Gate) {
	return s.rateLimit, s.inflight
}

// SetBearerVerifier adds OIDC access tokens to /v1 next to the static tokens.
// Call it before Handler.
func (s *Server) SetBearerVerifier(v auth.BearerVerifier) {
	s.bearer = v
}

// limit applies the per-actor quota and in-flight bound. It runs after
// authentication, so it never counts an anonymous caller against an actor.
func (s *Server) limit(next http.Handler) http.Handler {
	if s.rateLimit == nil && s.inflight == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, _ := auth.FromContext(r.Context())
		key := principal.RateKey()
		// The in-flight slot is taken before the quota is charged, as the
		// remote MCP endpoint does: a request refused as busy must not spend
		// the budget both surfaces share. A quota refusal releases the slot.
		if s.inflight != nil {
			release, ok := s.inflight.Acquire(key)
			if !ok {
				w.Header().Set("Retry-After", "1")
				writeCoded(w, http.StatusTooManyRequests, "too_many_requests", "too many requests in flight for this credential")
				return
			}
			defer release()
		}
		if s.rateLimit != nil {
			if wait, ok := s.rateLimit.Allow(key); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
				writeCoded(w, http.StatusTooManyRequests, "rate_limited", "the request quota for this credential is exhausted")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
