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
	cmd := newValidate()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{root})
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
// field path, never the offending value, and fails on an error. A legacy page
// is reported as advisory and stays valid.
func Test32FValidateReportsContractFindingsWithSafeCodesAndPaths(t *testing.T) {
	out, err := validateTree(t, map[string]string{"data-access/payments/events.md": cliContract})
	if err != nil || !strings.Contains(out, "valid: 1 concepts, 0 skills, 1 data-access contracts (0 legacy advisory)") {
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

	legacy := "---\ntype: DataAccess\ntitle: Where to query\nstatus: stable\n---\n\n# Query\n"
	out, err = validateTree(t, map[string]string{"events/query.md": legacy})
	if err != nil || !strings.Contains(out, "[legacy-unstructured]") || !strings.Contains(out, "(1 legacy advisory)") {
		t.Fatalf("legacy page: err=%v out=%q", err, out)
	}
}
