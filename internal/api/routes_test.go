package api

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ratelimit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
)

func TestEveryProtectedRouteHasAPolicy(t *testing.T) {
	s := New(Deps{})
	registered := map[string]bool{}
	for _, rt := range s.protectedRoutes() {
		if registered[rt.pattern] {
			t.Fatalf("route %s registered twice", rt.pattern)
		}
		registered[rt.pattern] = true
		p, ok := routePolicies[rt.pattern]
		if !ok || len(p.roles) == 0 {
			t.Errorf("route %s has no role policy", rt.pattern)
		}
		for _, role := range p.roles {
			if role != auth.RoleAgent && role != auth.RoleCurator && role != auth.RoleReviewer {
				t.Errorf("route %s names unknown role %q", rt.pattern, role)
			}
		}
	}
	for pattern := range routePolicies {
		if !registered[pattern] {
			t.Errorf("policy %s names no registered route", pattern)
		}
	}
}

func TestRouteWithoutPolicyIsRefused(t *testing.T) {
	s := New(Deps{})
	called := false
	h := s.enforce("GET /v1/unlisted", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	authn, _ := auth.New([]config.Token{{Token: "curator-tok", WorkspaceID: "banking-demo", Role: "curator"}})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/unlisted", nil)
	req.Header.Set("Authorization", "Bearer curator-tok")
	authn.Middleware(h).ServeHTTP(rec, req)
	if called || rec.Code != http.StatusForbidden {
		t.Fatalf("unlisted route: called=%v status=%d", called, rec.Code)
	}
}

func roleTokens(t *testing.T) *auth.Authenticator {
	t.Helper()
	authn, err := auth.New([]config.Token{
		{Token: "agent-tok", WorkspaceID: "banking-demo", Role: "agent", ActorID: "alice"},
		{Token: "curator-tok", WorkspaceID: "banking-demo", Role: "curator", ActorID: "carol"},
		{Token: "reviewer-tok", WorkspaceID: "banking-demo", Role: "reviewer", ActorID: "rita"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return authn
}

// The expected statuses were recorded from the inline checks before the
// central policy existed, on a server with no stores configured (so an
// allowed role reaches a 503). Order: agent, curator, reviewer.
var routeRoleStatus = map[string][3]int{
	"GET /v1/workspace":                   {503, 503, 503},
	"GET /v1/search":                      {503, 503, 503},
	"GET /v1/knowledge":                   {503, 503, 503},
	"POST /v1/context":                    {503, 503, 503},
	"GET /v1/gaps":                        {503, 503, 503},
	"POST /v1/gaps":                       {503, 503, 403},
	"GET /v1/gaps/x1":                     {503, 503, 503},
	"POST /v1/gaps/x1/decision":           {403, 503, 503},
	"GET /v1/proposals":                   {403, 503, 503},
	"GET /v1/evaluations":                 {403, 503, 503},
	"GET /v1/evaluations/executions":      {403, 503, 503},
	"GET /v1/evaluations/executions/x1":   {403, 503, 503},
	"GET /v1/metrics/learning":            {403, 503, 503},
	"GET /v1/review":                      {403, 503, 503},
	"POST /v1/experience/events":          {503, 403, 403},
	"GET /v1/experience/runs":             {503, 503, 403},
	"GET /v1/experience/runs/x1":          {503, 503, 403},
	"GET /v1/experience/stats":            {403, 503, 403},
	"POST /v1/feedback":                   {503, 503, 503},
	"GET /v1/feedback":                    {403, 503, 503},
	"GET /v1/feedback/x1":                 {503, 503, 503},
	"POST /v1/feedback/x1/classification": {403, 403, 503},
	"POST /v1/feedback/x1/dismissal":      {403, 403, 503},
	"GET /v1/learning-candidates":         {403, 503, 503},
	"GET /v1/learning-candidates/x1":      {403, 503, 503},
}

var requestIDField = regexp.MustCompile(`"request_id":"[^"]*"`)

func serve(h http.Handler, route, role, query string) *httptest.ResponseRecorder {
	method, path, _ := strings.Cut(route, " ")
	req := httptest.NewRequest(method, path+query, strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+role+"-tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestRouteRolePolicyMatchesInlineChecks proves the central policy changes no
// response: every route and role gets the recorded status, and the same
// status and body as the handlers' own inline checks without the policy.
func TestRouteRolePolicyMatchesInlineChecks(t *testing.T) {
	authn := roleTokens(t)
	s := New(Deps{
		Authn: authn,
	})
	withPolicy := apicontract.Wrap(t, s.Handler())
	bare := http.NewServeMux()
	for _, rt := range s.protectedRoutes() {
		bare.Handle(rt.pattern, rt.handler)
	}
	inline := authn.Middleware(bare)
	if len(routeRoleStatus) != len(s.protectedRoutes()) {
		t.Fatalf("status table has %d routes, server has %d", len(routeRoleStatus), len(s.protectedRoutes()))
	}
	for route, want := range routeRoleStatus {
		for i, role := range []string{"agent", "curator", "reviewer"} {
			for _, query := range []string{"", "?workspace_id=other-demo"} {
				got := serve(withPolicy, route, role, query)
				ref := serve(inline, route, role, query)
				if query == "" && got.Code != want[i] {
					t.Errorf("%s as %s = %d, want %d (%s)", route, role, got.Code, want[i], got.Body.String())
				}
				gb := requestIDField.ReplaceAllString(got.Body.String(), "")
				rb := requestIDField.ReplaceAllString(ref.Body.String(), "")
				if got.Code != ref.Code || gb != rb {
					t.Errorf("%s as %s%s: policy %d %s, inline %d %s", route, role, query, got.Code, gb, ref.Code, rb)
				}
			}
		}
	}
}

func TestRateLimitPerActor(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	s := New(Deps{
		Authn:       roleTokens(t),
		ActorLimits: ActorLimits{Quota: ratelimit.NewLimiter(2, clock)},
	})
	h := apicontract.Wrap(t, s.Handler())
	for i := range 2 {
		if rec := serve(h, "GET /v1/workspace", "agent", ""); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("call %d limited", i)
		}
	}
	rec := serve(h, "GET /v1/workspace", "agent", "")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "rate_limited") {
		t.Fatalf("third call = %d retry=%q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
	if rec := serve(h, "GET /v1/workspace", "curator", ""); rec.Code == http.StatusTooManyRequests {
		t.Fatal("another actor shares the quota")
	}
	// An unauthenticated caller is not counted against anyone.
	req := httptest.NewRequest(http.MethodGet, "/v1/workspace", nil)
	anon := httptest.NewRecorder()
	h.ServeHTTP(anon, req)
	if anon.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d", anon.Code)
	}
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
	if rec := serve(h, "GET /v1/workspace", "agent", ""); rec.Code == http.StatusTooManyRequests {
		t.Fatal("quota did not refill")
	}
}

func TestConcurrencyLimitPerActor(t *testing.T) {
	s := New(Deps{
		Authn:       roleTokens(t),
		ActorLimits: NewActorLimits(0, 1),
	})
	entered, release := make(chan struct{}), make(chan struct{})
	blocking := s.limit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	h := s.authn.Middleware(blocking)
	done := make(chan struct{})
	go func() { serve(h, "GET /v1/workspace", "agent", ""); close(done) }()
	<-entered
	rec := serve(h, "GET /v1/workspace", "agent", "")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("second in-flight call = %d", rec.Code)
	}
	close(release)
	<-done
}

// A request refused as busy does not spend the actor's quota, and a quota
// refusal does not keep the in-flight slot.
func TestBusyRefusalDoesNotSpendQuota(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := New(Deps{
		Authn: roleTokens(t),
		ActorLimits: ActorLimits{
			Quota:    ratelimit.NewLimiter(2, func() time.Time { return now }),
			InFlight: ratelimit.NewGate(1),
		},
	})
	entered, release := make(chan struct{}), make(chan struct{})
	blocking := s.limit(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case entered <- struct{}{}:
			<-release
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	h := s.authn.Middleware(blocking)
	done := make(chan struct{})
	go func() { serve(h, "GET /v1/workspace", "agent", ""); close(done) }()
	<-entered
	for range 5 {
		if rec := serve(h, "GET /v1/workspace", "agent", ""); !strings.Contains(rec.Body.String(), "too_many_requests") {
			t.Fatalf("busy call = %d %s", rec.Code, rec.Body.String())
		}
	}
	close(release)
	<-done
	// One token is left: the busy refusals spent none.
	if rec := serve(h, "GET /v1/workspace", "agent", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("call after busy refusals = %d %s", rec.Code, rec.Body.String())
	}
	if rec := serve(h, "GET /v1/workspace", "agent", ""); !strings.Contains(rec.Body.String(), "rate_limited") {
		t.Fatalf("over quota = %d %s", rec.Code, rec.Body.String())
	}
	// The quota refusal released its slot: a busy answer would mean it leaked.
	if rec := serve(h, "GET /v1/workspace", "agent", ""); !strings.Contains(rec.Body.String(), "rate_limited") {
		t.Fatalf("slot leaked: %d %s", rec.Code, rec.Body.String())
	}
}
