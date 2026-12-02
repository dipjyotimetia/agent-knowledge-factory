package sharepoint

import (
	"context"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

func init() {
	if err := akfsource.Register("sharepoint", build); err != nil {
		panic(err)
	}
}

func build(cfg akfsource.HostConfig) (akfsource.Connector, error) {
	var drives []string
	if cfg.Extra["drive_ids"] != "" {
		for _, id := range splitComma(cfg.Extra["drive_ids"]) {
			if id != "" {
				drives = append(drives, id)
			}
		}
	}
	var budget ingestion.Budget
	if cfg.Budget != nil {
		budget = budgetFunc(cfg.Budget.Reserve)
	}
	return NewConnector(ConnectorConfig{
		SourceID: cfg.SourceID, BaseURL: cfg.BaseURL, Token: cfg.Token,
		TenantID: cfg.Extra["tenant_id"], ClientID: cfg.Extra["client_id"], SiteID: cfg.Extra["site_id"],
		SiteHost: cfg.Extra["site_host"], SitePath: cfg.Extra["site_path"], Auth: cfg.Extra["auth"],
		Hosts: cfg.Hosts, DriveIDs: drives, MaxBytes: cfg.MaxBytes, Budget: budget,
		AllowLoopback: cfg.AllowLoopback, Sleep: cfg.Sleep, Now: cfg.Now,
	})
}

type budgetFunc func(context.Context) error

func (f budgetFunc) Reserve(ctx context.Context) error { return f(ctx) }

func splitComma(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return out
}
