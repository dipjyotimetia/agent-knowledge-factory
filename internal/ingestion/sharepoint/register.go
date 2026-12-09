package sharepoint

import (
	"strings"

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
		for id := range strings.SplitSeq(cfg.Extra["drive_ids"], ",") {
			if id != "" {
				drives = append(drives, id)
			}
		}
	}
	return NewConnector(ConnectorConfig{
		SourceID: cfg.SourceID, BaseURL: cfg.BaseURL, Token: cfg.Token,
		TenantID: cfg.Extra["tenant_id"], ClientID: cfg.Extra["client_id"], SiteID: cfg.Extra["site_id"],
		SiteHost: cfg.Extra["site_host"], SitePath: cfg.Extra["site_path"], Auth: cfg.Extra["auth"],
		Hosts: cfg.Hosts, DriveIDs: drives, MaxBytes: cfg.MaxBytes, Budget: cfg.Budget,
		AllowLoopback: cfg.AllowLoopback, Sleep: cfg.Sleep, Now: cfg.Now,
	})
}
