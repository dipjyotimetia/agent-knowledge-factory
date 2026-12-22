package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validateTree(t *testing.T, files map[string]string) (string, error) {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := newRoot()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"validate", root})
	err := cmd.Execute()
	return out.String(), err
}

const cliContract = `---
type: DataAccess
title: Read events
status: stable
sources:
  - id: src
    resource: https://github.com/acme/contracts/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/a.avsc
data_access:
  schema_version: 1
  id: events
  domain: payments
  owner: payments-platform
  provider: kafka
  source_ref: {connection_id: banking-contracts, resource_id: movement.lifecycle.v2}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: payments-read-policy
    required_permissions: [topic-read]
    parameter_schema: {type: object, properties: {event_id: {type: string}}, additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: events-avro, revision: r1, checks: [schema-match]}
  scope: workspace
  classification: workspace-shareable
  sources: [src]
  last_reviewed: 2026-11-24
  review_due: 2036-11-24
---

# Read events
`

// 32-F: kfactory validate reports data-access findings with a stable code and a
// field path, never the offending value, and fails on an error. A DataAccess
// page without a data_access contract is an error.
func Test32FValidateReportsContractFindingsWithSafeCodesAndPaths(t *testing.T) {
	out, err := validateTree(t, map[string]string{"data-access/payments/events.md": cliContract})
	if err != nil || !strings.Contains(out, "valid: 1 concepts, 0 skills, 1 data-access contracts\n") {
		t.Fatalf("valid tree: err=%v out=%q", err, out)
	}
	if !strings.Contains(out, "[registry-unchecked]") {
		t.Fatalf("a structural check must say the registry was not consulted: %q", out)
	}

	broken := strings.Replace(cliContract, "auth_ref: payments-read-policy", "auth_ref: env:KAFKA_PASSWORD", 1)
	broken = strings.Replace(broken, "  owner: payments-platform\n", "", 1)
	out, err = validateTree(t, map[string]string{"data-access/payments/events.md": broken})
	if err == nil {
		t.Fatalf("an invalid contract passed: %q", out)
	}
	for _, want := range []string{"[credential-in-contract] data_access.access.auth_ref", "[missing-field] data_access.owner"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "KAFKA_PASSWORD") {
		t.Fatalf("output echoes the offending value:\n%s", out)
	}

	uncontracted := "---\ntype: DataAccess\ntitle: Where to query\nstatus: stable\n---\n\n# Query\n"
	out, err = validateTree(t, map[string]string{"events/query.md": uncontracted})
	if err == nil || strings.Contains(out, "valid:") {
		t.Fatalf("a DataAccess page without a contract passed: err=%v out=%q", err, out)
	}
}

// `kfactory validate` checks a knowledge tree and loads no configuration. The
// commands that load the configuration (init, search, curate and the rest)
// go through config.Load, which now also refuses a malformed factoryd or
// worker process setting, so an operator sees it before a deploy.
func TestConfigLoadingCommandsRefuseBadProcessSettings(t *testing.T) {
	t.Setenv("AKF_CONFIG", "")
	t.Setenv("AKF_CONFIG_YAML", "")
	for name, tc := range map[string]struct{ value, want string }{
		"AKF_WORKER_STOP_TIMEOUT": {"soon", "AKF_WORKER_STOP_TIMEOUT must be a duration from 1s to 1h"},
		"AKF_METRICS_ADDR":        {"0.0.0.0:9090", "needs AKF_METRICS_TOKEN"},
		"TEMPORAL_TLS_CERT":       {"/tls/cert.pem", "TEMPORAL_TLS_CERT and TEMPORAL_TLS_KEY must be set together"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("AKF_METRICS_TOKEN", "")
			t.Setenv("TEMPORAL_TLS_KEY", "")
			t.Setenv(name, tc.value)
			root := newRoot()
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			root.SetArgs([]string{"init", "--workspace", "ws"})
			err := root.Execute()
			if err == nil || !strings.HasPrefix(err.Error(), "load config: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
