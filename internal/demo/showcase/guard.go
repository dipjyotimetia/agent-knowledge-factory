package showcase

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// WorkspacePrefix marks a workspace the showcase created. Nothing else is
// ever written to, and cleanup deletes only workspaces with this prefix.
const WorkspacePrefix = "demo-v2-"

// credentialVars are environment variables that carry a real credential or
// select a real endpoint. A showcase run refuses to start with any of them
// set: the default mode uses no credential and no network.
var credentialVars = []string{
	"GITHUB_APP_ID", "GITHUB_APP_INSTALLATION_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_TOKEN", "GH_TOKEN", "GITHUB_READONLY_TOKEN",
	"NOTION_READONLY_TOKEN", "SLACK_READONLY_TOKEN", "AKF_MODEL_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY", "TEMPORAL_API_KEY",
	"TEMPORAL_TLS_CERT", "TEMPORAL_TLS_KEY",
}

// ErrRefused means a showcase run was refused before it touched anything.
var ErrRefused = errors.New("showcase: refused")

// Guard refuses a run that is not safely local and synthetic. env reads the
// environment. dsns are the database connection strings the run will use and
// workspaces the workspace IDs it will create.
func Guard(env func(string) string, dsns, workspaces []string) error {
	var problems []string
	for _, name := range credentialVars {
		if env(name) != "" {
			problems = append(problems, name+" is set: unset real credentials before a showcase run")
		}
	}
	if v := strings.ToLower(env("AKF_ENV")); v == "production" || v == "prod" || env("AKF_PRODUCTION") == "1" {
		problems = append(problems, "the environment is marked production")
	}
	for _, dsn := range dsns {
		if err := localDSN(dsn); err != nil {
			problems = append(problems, err.Error())
		}
	}
	for _, ws := range workspaces {
		if !strings.HasPrefix(ws, WorkspacePrefix) {
			problems = append(problems, fmt.Sprintf("workspace %q is not a demo workspace (prefix %s)", ws, WorkspacePrefix))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrRefused, strings.Join(problems, "; "))
	}
	return nil
}

// localDSN accepts a Unix socket, loopback or localhost database. Anything
// else could be a shared or production database. The string is resolved the
// way the driver resolves it, so the keyword/value form, the URL form, a
// ?host= parameter, every host of a multi-host string and the PGHOST or
// service-file defaults are all checked.
func localDSN(dsn string) error {
	if dsn == "" {
		return errors.New("an empty database connection string")
	}
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return errors.New("a database connection string that cannot be parsed")
	}
	hosts := []string{cfg.Host}
	for _, fb := range cfg.Fallbacks {
		hosts = append(hosts, fb.Host)
	}
	for _, host := range hosts {
		if !localHost(host) {
			return fmt.Errorf("database host %q is not local", host)
		}
	}
	return nil
}

// localHost reports whether host is a Unix socket directory, localhost or a
// loopback address. An empty host is not local: the driver always resolves
// one, so an empty value means something unexpected.
func localHost(host string) bool {
	switch {
	case host == "":
		return false
	case strings.HasPrefix(host, "/"), host == "localhost":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
