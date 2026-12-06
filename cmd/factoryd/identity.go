package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// configureIdentity attaches OIDC verification and the per-actor limits to the
// control API. A verifier that cannot be built stops startup: /v1 is either
// protected as configured or not served.
func configureIdentity(ctx context.Context, log *slog.Logger, cfg config.Config, server *api.Server) error {
	id := cfg.Identity
	if id.RateLimit.On() {
		server.SetRateLimit(id.RateLimit.PerMinute(), id.RateLimit.Concurrent())
	} else {
		log.Warn("control API rate limit is off (identity.rate_limit.enabled: false)")
	}
	if !id.OIDC.Enabled {
		return nil
	}
	o := id.OIDC
	groupWorkspace := ""
	if len(o.GroupRoles) > 0 {
		groupWorkspace = cfg.Workspace.ID
	}
	verifier, err := auth.NewOAuthVerifier(auth.OAuthConfig{
		Issuer: o.Issuer, Audience: o.Audience, JWKSURL: o.JWKSURL, Algorithms: o.OAuthAlgorithms(),
		ClockSkew: o.Skew(), Principals: o.AllowlistPrincipals(), AllowInsecureHTTP: cfg.Dev,
		GroupClaims: o.Claims(), GroupRoles: o.RoleMap(), GroupTags: config.TagMap(o.GroupTags), GroupWorkspace: groupWorkspace,
	})
	if err != nil {
		return err
	}
	warm, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := verifier.Warm(warm); err != nil {
		log.Warn("control API OIDC key set is not loaded yet; OIDC tokens fail closed until it is")
	}
	server.SetBearerVerifier(verifier)
	return nil
}
