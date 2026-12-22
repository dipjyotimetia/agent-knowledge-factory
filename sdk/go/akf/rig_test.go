package akf_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/fakeissuer"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
	"github.com/google/uuid"
)

// rig is the whole service behind one TLS test server: the remote MCP endpoint
// and the control API, over the real index, gap, feedback and experience
// services on PostgreSQL as the row-level-security application role. A hook in
// front of both injects faults and records what the client actually sent.
type rig struct {
	t          *testing.T
	srv        *httptest.Server
	iss        *fakeissuer.Issuer
	admin, app *postgres.DB
	svc        *index.Service
	wsA, wsB   string
	remote     *mcpserver.Remote

	mu   sync.Mutex
	hook func(w http.ResponseWriter, r *http.Request, body []byte) bool
	seen []seenRequest
}

type seenRequest struct {
	Method, Path, Auth, Body string
}

func (r *rig) setHook(h func(w http.ResponseWriter, req *http.Request, body []byte) bool) {
	r.mu.Lock()
	r.hook = h
	r.mu.Unlock()
}

func (r *rig) requests() []seenRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]seenRequest(nil), r.seen...)
}

func (r *rig) reset() {
	r.mu.Lock()
	r.seen, r.hook = nil, nil
	r.mu.Unlock()
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigWith(t, true)
}

// newRigWith builds the rig with experience ingestion on or off. Off is how
// the service ships: REST answers experience_disabled and MCP does not
// register experience_submit_events.
func newRigWith(t *testing.T, experienceOn bool) *rig {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	r := &rig{t: t, admin: admin, app: app, wsA: "sdk-a-" + uuid.NewString(), wsB: "sdk-b-" + uuid.NewString(), iss: fakeissuer.New(t)}
	for _, ws := range []string{r.wsA, r.wsB} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws}); err != nil {
			t.Fatal(err)
		}
	}
	r.svc = index.NewFixture(t, app)
	rcfg := retrieval.DefaultConfig()
	rcfg.Mode = retrieval.ModeSections
	rcfg.Apply(r.svc)
	public := retrieval.NewPublic(r.svc, retrieval.Engine{Config: rcfg})
	log := slog.New(slog.DiscardHandler)

	r.srv = httptest.NewUnstartedServer(nil)
	r.srv.EnableHTTP2 = false
	r.srv.StartTLS()
	t.Cleanup(r.srv.Close)
	host := strings.TrimPrefix(r.srv.URL, "https://")

	principals := []config.MCPPrincipal{
		{Subject: "agent-a", WorkspaceID: r.wsA, ActorID: "actor-a", Role: "agent"},
		{Subject: "agent-b", WorkspaceID: r.wsB, ActorID: "actor-b", Role: "agent"},
	}
	mcfg := config.MCPHTTP{
		Enabled: true, PublicURL: "https://akf.test", AllowedHosts: []string{host}, ToolCallsPerMinute: 600,
		TLS:  config.MCPTLS{Mode: config.MCPTLSServer, CertFile: "unused", KeyFile: "unused"},
		Auth: config.MCPAuth{Mode: config.MCPAuthOAuth, Issuer: r.iss.Name, JWKSURL: "https://issuer.test/jwks", Audience: r.iss.Audience, Principals: principals},
	}
	verifier, err := auth.NewOAuthVerifier(auth.OAuthConfig{Issuer: r.iss.Name, Audience: r.iss.Audience, JWKSURL: r.iss.JWKSURL(),
		Principals: principals, AllowInsecureHTTP: true, HTTPClient: r.iss.Client()})
	if err != nil {
		t.Fatal(err)
	}
	expCfg := config.Experience{Enabled: experienceOn, RateEventsPerMinute: 10000}
	expSvc := experience.NewService(app, expCfg)
	deps := mcpserver.RemoteDeps{Reader: r.svc.Published(), Retrieval: public, Gaps: gaps.NewService(app), Logger: log}
	if experienceOn {
		deps.Experience = expSvc
	}
	server := mcpserver.NewRemote(deps)
	r.remote, err = mcpserver.NewRemoteHandler(mcpserver.RemoteOptions{Server: server, Config: mcfg, Verifier: verifier, Ready: verifier.Ready, Logger: log})
	if err != nil {
		t.Fatal(err)
	}

	authn, err := auth.New([]config.Token{
		{Token: "rest-a", WorkspaceID: r.wsA, Role: auth.RoleAgent, ActorID: "actor-a"},
		{Token: "rest-b", WorkspaceID: r.wsB, Role: auth.RoleAgent, ActorID: "actor-b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	intake := gaps.NewService(app)
	rest := api.New(api.Deps{
		Logger:     log,
		Ready:      app,
		Workspaces: app,
		Authn:      authn,
		Knowledge:  r.svc.Published(),
		Retrieval:  public,
		GapIntake:  intake,
		Gaps:       intake,
		Feedback:   &feedback.Store{DB: app},
		Experience: expSvc,
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", r.remote.Handler())
	mux.Handle("/", apicontract.Wrap(t, rest.Handler()))
	r.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		r.mu.Lock()
		r.seen = append(r.seen, seenRequest{req.Method, req.URL.Path, req.Header.Get("Authorization"), string(body)})
		hook := r.hook
		r.mu.Unlock()
		if hook != nil && hook(w, req, body) {
			return
		}
		mux.ServeHTTP(w, req)
	})
	return r
}

func (r *rig) prefix(ws string) string { return "kb://" + ws[len(ws)-6:] }

func (r *rig) reindex(ws, sha string, limit string) {
	r.t.Helper()
	root := r.t.TempDir()
	files := map[string]string{
		"index.md":  "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: " + r.prefix(ws) + "\n---\n# R\n",
		"limits.md": "---\ntype: Note\ntitle: Payment limits\nstatus: stable\n---\n\n# Limits\n\nThe retail daily limit is " + limit + " AUD.\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := r.svc.Reindex(context.Background(), ws, sha, root); err != nil {
		r.t.Fatal(err)
	}
}

// client builds an SDK client for subject. Kind REST uses the static token of
// the same workspace.
func (r *rig) client(kind akf.Kind, ws string, mod func(*akf.Options)) *akf.Client {
	r.t.Helper()
	sub, rest := "agent-a", "rest-a"
	if ws == r.wsB {
		sub, rest = "agent-b", "rest-b"
	}
	opts := akf.Options{
		BaseURL: r.srv.URL, HTTPClient: r.srv.Client(), Kind: kind,
		Token: func(context.Context) (string, error) {
			if kind == akf.KindREST {
				return rest, nil
			}
			return r.iss.Token(sub, auth.ScopeKnowledgeRead, auth.ScopeKnowledgeReport, auth.ScopeExperienceWrite), nil
		},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	if mod != nil {
		mod(&opts)
	}
	c, err := akf.New(opts)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = c.Close() })
	return c
}
