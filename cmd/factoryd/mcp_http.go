package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ratelimit"
)

// remoteInputs are the stores the remote MCP endpoint reads and writes. They
// are the same services the control API and the stdio server use, so the three
// surfaces cannot disagree about a rule.
type remoteInputs struct {
	Reader     mcpserver.Reader
	Retrieval  mcpserver.Retrieval
	Gaps       mcpserver.Reporter
	Experience mcpserver.Experience
	Start      func(context.Context, string) error
	// Authn holds the static bearer tokens. It is used only in development.
	Authn *auth.Authenticator
	// SharedLimit and SharedInflight are the control API's per-actor budget,
	// spent by tool calls too. Nil when identity.rate_limit is off.
	SharedLimit    *ratelimit.Limiter
	SharedInflight *ratelimit.Gate
}

// remoteMCP is the mounted Streamable HTTP endpoint.
type remoteMCP struct {
	remote *mcpserver.Remote
	// TLSCert and TLSKey are set when factoryd terminates TLS itself.
	TLSCert, TLSKey string
}

// buildRemoteMCP builds the endpoint or returns an explicit error. It never
// returns a partly configured endpoint: a missing store, a missing credential
// verifier or an unsafe setting stops startup, so the endpoint is either fully
// protected or absent.
func buildRemoteMCP(ctx context.Context, log *slog.Logger, cfg config.Config, in remoteInputs) (*remoteMCP, error) {
	h := cfg.MCP.HTTP
	if err := h.Validate(cfg.Dev, cfg.Workspace.ID); err != nil {
		return nil, err
	}
	if cfg.Workspace.ID == "" {
		return nil, errors.New("remote mcp requires workspace.workspace_id")
	}
	if in.Reader == nil || in.Retrieval == nil || in.Gaps == nil {
		return nil, errors.New("remote mcp requires the database: it serves published knowledge and records gaps")
	}
	var verifier auth.BearerVerifier
	var ready func() bool
	switch h.Auth.Mode {
	case config.MCPAuthOAuth:
		oauth, err := auth.NewOAuthVerifier(auth.OAuthConfig{
			Issuer: h.Auth.Issuer, Audience: h.AudienceValue(), JWKSURL: h.Auth.JWKSURL, Algorithms: h.Auth.OAuthAlgorithms(),
			ClockSkew: h.Auth.Skew(), Principals: h.Auth.Principals, AllowInsecureHTTP: cfg.Dev,
			GroupClaims: h.Auth.Claims(), GroupTags: config.TagMap(h.Auth.GroupTags),
			GroupRoles: h.Auth.AgentRoleMap(), GroupWorkspace: cfg.Workspace.ID,
		})
		if err != nil {
			return nil, err
		}
		warm, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := oauth.Warm(warm); err != nil {
			// Not fatal: the verifier fails closed until the key set loads and
			// readiness reports the endpoint as degraded.
			log.Warn("mcp issuer key set is not loaded yet; requests fail closed until it is")
		}
		cancel()
		verifier, ready = oauth, oauth.Ready
	case config.MCPAuthStaticToken:
		if in.Authn == nil {
			return nil, errors.New("static_bearer mode needs configured tokens")
		}
		log.Warn("remote MCP accepts static bearer tokens: development mode, not OAuth 2.1 and not for production")
		verifier = auth.StaticVerifier{Authn: in.Authn}
	}
	server := mcpserver.NewRemote(mcpserver.RemoteDeps{
		Reader: in.Reader, Retrieval: in.Retrieval, Gaps: in.Gaps, Experience: in.Experience,
		Start: in.Start, StartWorkspace: cfg.Workspace.ID, RetrievalOnly: cfg.RetrievalOnly(), NoCurator: cfg.Workspace.Local(), Logger: log,
	})
	remote, err := mcpserver.NewRemoteHandler(mcpserver.RemoteOptions{
		Server: server, Config: h, Dev: cfg.Dev, Verifier: verifier, Ready: ready, Logger: log,
		BoundWorkspace: cfg.Workspace.ID, SharedLimit: in.SharedLimit, SharedInflight: in.SharedInflight,
	})
	if err != nil {
		return nil, err
	}
	return &remoteMCP{remote: remote, TLSCert: h.TLS.CertFile, TLSKey: h.TLS.KeyFile}, nil
}

// Status is the readiness word for /readyz.
func (m *remoteMCP) Status() string {
	if m == nil {
		return "disabled"
	}
	return m.remote.Status()
}

// Mount puts /mcp and its protected resource metadata in front of the control
// API. Nothing else changes: every other path reaches the API handler as before.
func (m *remoteMCP) Mount(api http.Handler) http.Handler {
	if m == nil {
		return api
	}
	mux := http.NewServeMux()
	mux.Handle(config.MCPResourcePath, m.remote.Handler())
	mux.Handle("/.well-known/oauth-protected-resource", m.remote.MetadataHandler())
	mux.Handle("/.well-known/oauth-protected-resource"+config.MCPResourcePath, m.remote.MetadataHandler())
	mux.Handle("/", api)
	return mux
}
