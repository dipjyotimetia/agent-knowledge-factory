package sharepoint

import (
	"errors"
	"slices"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
)

// A national cloud's credential goes to that cloud's login authority, never
// to the Graph host. An unknown host is refused before any request.
func TestTokenAuthorityPerCloud(t *testing.T) {
	cases := []struct {
		base, token, scope string
		hosts              []string
	}{
		{"", "https://login.microsoftonline.com/tenant/oauth2/v2.0/token", "https://graph.microsoft.com/.default",
			[]string{"graph.microsoft.com", "login.microsoftonline.com"}},
		{"https://graph.microsoft.us/v1.0", "https://login.microsoftonline.us/tenant/oauth2/v2.0/token", "https://graph.microsoft.us/.default",
			[]string{"graph.microsoft.us", "login.microsoftonline.us"}},
		{"https://dod-graph.microsoft.us/v1.0", "https://login.microsoftonline.us/tenant/oauth2/v2.0/token", "https://dod-graph.microsoft.us/.default",
			[]string{"dod-graph.microsoft.us", "login.microsoftonline.us"}},
		{"https://microsoftgraph.chinacloudapi.cn/v1.0", "https://login.chinacloudapi.cn/tenant/oauth2/v2.0/token", "https://microsoftgraph.chinacloudapi.cn/.default",
			[]string{"microsoftgraph.chinacloudapi.cn", "login.chinacloudapi.cn"}},
	}
	for _, tc := range cases {
		conn, err := NewConnector(ConnectorConfig{SourceID: "sp", BaseURL: tc.base, Token: "s", TenantID: "tenant", ClientID: "c", SiteID: "site"})
		if err != nil {
			t.Fatalf("%s: %v", tc.base, err)
		}
		if got := conn.tokenEndpoint(); got != tc.token {
			t.Errorf("%s: token endpoint %s", tc.base, got)
		}
		if got := conn.scope(); got != tc.scope {
			t.Errorf("%s: scope %s", tc.base, got)
		}
		if !slices.Equal(conn.cfg.Hosts, tc.hosts) {
			t.Errorf("%s: default hosts %v", tc.base, conn.cfg.Hosts)
		}
	}
	for _, base := range []string{
		"https://graph.example.com/v1.0", "https://graph.microsoft.com.evil.test/v1.0",
		"https://graph.microsoft.com:8443/v1.0", "https://127.0.0.1:9/v1.0",
	} {
		if _, err := NewConnector(ConnectorConfig{SourceID: "sp", BaseURL: base, Token: "s", TenantID: "t", ClientID: "c", SiteID: "site"}); !errors.Is(err, ingestion.ErrNotAllowlisted) {
			t.Errorf("%s accepted: %v", base, err)
		}
	}
	// The loopback fixture keeps its own token endpoint, only with loopback on.
	conn, err := NewConnector(ConnectorConfig{SourceID: "sp", BaseURL: "http://127.0.0.1:9/v1.0", Token: "s", TenantID: "t", ClientID: "c", SiteID: "site", AllowLoopback: true})
	if err != nil || conn.tokenEndpoint() != "http://127.0.0.1:9/oauth2/v2.0/token" {
		t.Fatalf("fixture: %v", err)
	}
}
