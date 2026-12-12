package config_test

import (
	"slices"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// The scopes are defined in internal/auth. config keeps its own list to
// validate mcp.http.auth.principals[].scopes without importing auth; the two
// lists must stay equal.
func TestMCPScopesMatchAuth(t *testing.T) {
	if !slices.Equal(config.MCPScopes, auth.Scopes()) {
		t.Fatalf("config accepts scopes %v, auth defines %v", config.MCPScopes, auth.Scopes())
	}
}
