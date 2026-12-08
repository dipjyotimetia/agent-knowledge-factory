package dataaccess_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
)

const (
	sha1Hex  = "8e6680d683ac728f0f089bd60e4a96576ab4ed45"
	srcURL   = "https://github.com/acme/contracts/blob/" + sha1Hex + "/contracts/avro/movement-lifecycle-event.avsc"
	protoURL = "https://github.com/acme/contracts/blob/" + sha1Hex + "/contracts/proto/ledger.proto"
	wfURL    = "https://github.com/acme/contracts/blob/" + sha1Hex + "/contracts/temporal/transfer.md"
)

var now = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func policy() dataaccess.Policy { return dataaccess.Policy{Now: now} }

func registry() dataaccess.StaticRegistry {
	return dataaccess.StaticRegistry{
		Connections: map[string]dataaccess.SourceInfo{
			"banking-contracts": {ConnectionID: "banking-contracts", Provider: "github", Allowed: true, Reason: "ok"},
			"revoked-source":    {ConnectionID: "revoked-source", Provider: "github", Allowed: false, Reason: "denied"},
		},
		Resources: map[string]string{srcURL: "banking-contracts", protoURL: "banking-contracts", wfURL: "banking-contracts"},
	}
}

// kafkaPage is the specification's example, made concrete.
const kafkaPage = `---
type: DataAccess
title: Read movement lifecycle events
description: How to read movement lifecycle events. It holds no rows and grants no access.
status: stable
sources:
  - id: contract-src
    resource: ` + srcURL + `
    title: movement-lifecycle-event.avsc
data_access:
  schema_version: 1
  id: movement-lifecycle-events
  domain: payments
  owner: payments-platform
  provider: kafka
  source_ref: {connection_id: banking-contracts, resource_id: movement.lifecycle.v2}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: payments-read-policy
    required_permissions: [topic-read]
    parameter_schema: {type: object, properties: {event_id: {type: string}}, required: [event_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: movement-lifecycle-avro, revision: fixture-revision, checks: [schema-match]}
  scope: workspace
  classification: workspace-shareable
  sources: [contract-src]
  last_reviewed: 2026-11-24
  review_due: 2027-02-24
---

# Read movement lifecycle events
`

const grpcPage = `---
type: DataAccess
title: Read a ledger entry
status: stable
sources:
  - id: ledger-proto
    resource: ` + protoURL + `
data_access:
  schema_version: 1
  id: ledger-entry-lookup
  domain: ledger
  owner: ledger-team
  provider: grpc
  source_ref: {connection_id: banking-contracts, resource_id: ledger-service}
  access:
    tool: grpc.call
    mode: read-only
    auth_ref: ledger-read-policy
    required_permissions: [grpc-read]
    operation: acme.ledger.v1.Ledger/GetEntry
    parameter_schema: {type: object, properties: {entry_id: {type: string, maxLength: 64}}, required: [entry_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime, max_age_seconds: 60}
  validation: {contract_ref: ledger-proto, revision: fixture-revision, checks: [schema-match, required-fields]}
  scope: workspace
  classification: workspace-shareable
  sources: [ledger-proto]
  last_reviewed: 2026-11-24
  review_due: 2027-02-24
---

# Read a ledger entry
`

const temporalPage = `---
type: DataAccess
title: Query a transfer workflow
status: stable
sources:
  - id: transfer-doc
    resource: ` + wfURL + `
data_access:
  schema_version: 1
  id: transfer-status-query
  domain: payments
  owner: payments-platform
  provider: temporal
  source_ref: {connection_id: banking-contracts, resource_id: transfer-workflow}
  access:
    tool: temporal.query
    mode: read-only
    auth_ref: transfer-query-policy
    required_permissions: [workflow-query]
    operation: get_transfer_status
    parameter_schema: {type: object, properties: {workflow_id: {type: string}}, required: [workflow_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: transfer-workflow-query, revision: fixture-revision, checks: [result-shape]}
  scope: workspace
  classification: workspace-shareable
  sources: [transfer-doc]
  last_reviewed: 2026-11-24
  review_due: 2027-02-24
---

# Query a transfer workflow
`

// load parses one page text into a one-concept bundle.
func load(t *testing.T, path, text string) *okf.Bundle {
	t.Helper()
	concept, diags, ok := okf.ParseConcept(path, []byte(text), now)
	if !ok {
		t.Fatalf("%s: not a concept: %v", path, diags)
	}
	concept.Path, concept.ID = path, strings.TrimSuffix(path, ".md")
	return &okf.Bundle{Concepts: []okf.Concept{concept}}
}

func bundleOf(t *testing.T, pages map[string]string) *okf.Bundle {
	t.Helper()
	out := &okf.Bundle{}
	for path, text := range pages {
		out.Concepts = append(out.Concepts, load(t, path, text).Concepts...)
	}
	return out
}

func mutate(t *testing.T, base, old, repl string) string {
	t.Helper()
	if !strings.Contains(base, old) {
		t.Fatalf("fixture does not contain %q", old)
	}
	return strings.Replace(base, old, repl, 1)
}

func codes(r dataaccess.Report) map[string]bool {
	out := map[string]bool{}
	for _, d := range r.Diagnostics {
		if d.Severity != okf.SeverityError {
			continue
		}
		if i := strings.Index(d.Message, "["); i == 0 {
			if j := strings.Index(d.Message, "]"); j > 0 {
				out[d.Message[1:j]] = true
			}
		}
	}
	return out
}

func TestSpecExamplePageIsValid(t *testing.T) {
	for name, page := range map[string]string{"kafka": kafkaPage, "grpc": grpcPage, "temporal": temporalPage} {
		t.Run(name, func(t *testing.T) {
			r := dataaccess.CheckBundle(load(t, "data-access/x/"+name+".md", page), registry(), policy())
			if r.Failed() || len(r.Contracts) != 1 {
				t.Fatalf("diagnostics = %v", r.Diagnostics)
			}
			if len(dataaccess.Errors(r.Contracts[0].Findings)) != 0 {
				t.Fatalf("findings = %v", r.Contracts[0].Findings)
			}
		})
	}
}

// 32-A: two different valid contracts coexist, each at a path derived from
// its own identity, and neither collides with the other or with one shared
// fixed path.
func Test32A_TwoContractsCoexistWithDistinctIdentity(t *testing.T) {
	r := dataaccess.CheckBundle(bundleOf(t, map[string]string{
		"data-access/payments/movement-lifecycle-events.md": kafkaPage,
		"data-access/ledger/ledger-entry-lookup.md":         grpcPage,
		"data-access/payments/transfer-status-query.md":     temporalPage,
	}), registry(), policy())
	if r.Failed() || len(r.Contracts) != 3 {
		t.Fatalf("diagnostics = %v", r.Diagnostics)
	}
	seen := map[string]string{}
	for _, e := range r.Contracts {
		path := dataaccess.PagePath(e.Contract)
		if prior, dup := seen[path]; dup {
			t.Fatalf("%s and %s share a path", prior, e.Contract.ID)
		}
		seen[path] = e.Contract.ID
		if path == "events/data-access.md" {
			t.Fatal("the shared fixed path is still derived")
		}
	}
	if got := dataaccess.PagePath(r.Contracts[0].Contract); got != "data-access/ledger/ledger-entry-lookup.md" {
		t.Fatalf("path = %s", got)
	}
}

// 32-B: duplicate ids, unknown fields and providers, invalid tools, write
// mode, credentials and missing sources are all rejected, each with a stable
// code and a safe path.
func Test32B_ContractsThatBreakTheSchemaAreRejected(t *testing.T) {
	type tc struct {
		name, old, repl, code string
	}
	cases := []tc{
		{"unknown provider", "provider: kafka", "provider: mongodb", "unknown-provider"},
		{"unknown field", "  scope: workspace\n", "  scope: workspace\n  extra_field: 1\n", "unknown-field"},
		{"unknown access field", "    mode: read-only\n", "    mode: read-only\n    retries: 3\n", "unknown-field"},
		{"invalid tool", "tool: kafka.consume", "tool: kafka.fetchall", "invalid-tool"},
		{"tool of another provider", "tool: kafka.consume", "tool: http.get", "tool-provider-mismatch"},
		{"write mode", "mode: read-only", "mode: read-write", "write-mode"},
		{"empty mode", "    mode: read-only\n", "    mode: \"\"\n", "missing-field"},
		{"destructive tool", "tool: kafka.consume", "tool: kafka.produce", "destructive-access"},
		{"destructive permission", "required_permissions: [topic-read]", "required_permissions: [topic-write]", "destructive-access"},
		{"unknown permission", "required_permissions: [topic-read]", "required_permissions: [topic-list]", "unknown-permission"},
		{"wildcard permission", "required_permissions: [topic-read]", "required_permissions: ['topic-*']", "destructive-access"},
		{"wildcard resource", "resource_id: movement.lifecycle.v2", "resource_id: 'movement.*'", "wildcard-access"},
		{"credential auth ref", "auth_ref: payments-read-policy", "auth_ref: env:KAFKA_PASSWORD", "credential-in-contract"},
		{"secret named auth ref", "auth_ref: payments-read-policy", "auth_ref: kafka-password-policy", "credential-in-contract"},
		{"missing source id", "sources: [contract-src]", "sources: [nowhere]", "source-not-in-page"},
		{"no sources", "sources: [contract-src]", "sources: []", "missing-field"},
		{"bad schema version", "schema_version: 1", "schema_version: 2", "schema-version"},
		{"restricted", "classification: workspace-shareable", "classification: restricted", "classification-not-publishable"},
		{"bad scope", "scope: workspace", "scope: team", "invalid-scope"},
		{"caching strategy", "strategy: query-at-runtime", "strategy: cache-then-read", "invalid-freshness"},
		{"review order", "review_due: 2027-02-24", "review_due: 2026-11-01", "review-order"},
		{"review not a date", "review_due: 2027-02-24", "review_due: soon", "invalid-date"},
		{"missing contract ref", "contract_ref: movement-lifecycle-avro, ", "", "missing-field"},
		{"missing schema check", "checks: [schema-match]", "checks: [result-shape]", "missing-schema-check"},
		{"unknown check", "checks: [schema-match]", "checks: [schema-match, deep-scan]", "invalid-check"},
		{"missing owner", "  owner: payments-platform\n", "", "missing-field"},
		{"upper case id", "id: movement-lifecycle-events", "id: Movement_Events", "invalid-id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, kafkaPage, c.old, c.repl)), registry(), policy())
			if !r.Failed() || !codes(r)[c.code] {
				t.Fatalf("want error %s, got %v", c.code, r.Diagnostics)
			}
			for _, d := range r.Diagnostics {
				for _, secret := range []string{"KAFKA_PASSWORD", "kafka-password-policy", "topic-*"} {
					if strings.Contains(d.Message, secret) {
						t.Fatalf("diagnostic echoes document content: %s", d.Message)
					}
				}
			}
		})
	}
}

func Test32B_DuplicateIDIsRejectedAcrossPaths(t *testing.T) {
	r := dataaccess.CheckBundle(bundleOf(t, map[string]string{
		"data-access/payments/a.md": kafkaPage,
		"data-access/payments/b.md": kafkaPage,
	}), registry(), policy())
	if !codes(r)["duplicate-id"] {
		t.Fatalf("diagnostics = %v", r.Diagnostics)
	}
	// The earlier path keeps the id. The later one is the duplicate.
	for _, d := range r.Diagnostics {
		if d.Severity == okf.SeverityError && d.Path != "data-access/payments/b.md" {
			t.Fatalf("error on the wrong path: %+v", d)
		}
	}
}

func Test32B_TheSourceRegistryDecidesSourceRef(t *testing.T) {
	cases := []struct {
		name, repl, code string
	}{
		{"unregistered connection", "connection_id: not-registered", "source-unregistered"},
		{"not shareable", "connection_id: revoked-source", "source-not-shareable"},
		{"connection that cites no source", "connection_id: other-registered", "source-mismatch"},
	}
	reg := registry()
	reg.Connections["other-registered"] = dataaccess.SourceInfo{ConnectionID: "other-registered", Allowed: true, Reason: "ok"}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := mutate(t, kafkaPage, "connection_id: banking-contracts", c.repl)
			r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", text), reg, policy())
			if !codes(r)[c.code] {
				t.Fatalf("want %s, got %v", c.code, r.Diagnostics)
			}
		})
	}
	t.Run("cited resource not registered", func(t *testing.T) {
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", kafkaPage), dataaccess.StaticRegistry{Connections: reg.Connections}, policy())
		if !codes(r)["source-unregistered"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("a revoked cited source", func(t *testing.T) {
		revoked := registry()
		revoked.Connections["banking-contracts"] = dataaccess.SourceInfo{ConnectionID: "banking-contracts", Allowed: false, Reason: "denied"}
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", kafkaPage), revoked, policy())
		if !codes(r)["source-not-shareable"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("without a registry the result says so", func(t *testing.T) {
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", kafkaPage), nil, policy())
		if r.Failed() {
			t.Fatalf("structural check failed: %v", r.Diagnostics)
		}
		found := false
		for _, f := range r.Contracts[0].Findings {
			found = found || f.Code == "registry-unchecked"
		}
		if !found {
			t.Fatal("a structural check must say the registry was not consulted")
		}
	})
}

// 32-E: content that must never be in a contract. These also feed the
// "no rows or secrets persisted" guarantee: a contract that holds them cannot
// become a published item at all.
func Test32E_CredentialsURLsLiteralsAndRowsAreRejected(t *testing.T) {
	cases := []struct {
		name, old, repl, code string
	}{
		{"url with credentials in a limitation", "scope: workspace\n", "scope: workspace\n  limitations: ['read from https://user:pw@kafka.internal:9092']\n", "credential-in-contract"},
		{"plain url", "scope: workspace\n", "scope: workspace\n  limitations: ['see https://kafka.internal:9092/topics']\n", "url-not-allowed"},
		{"aws key", "scope: workspace\n", "scope: workspace\n  limitations: ['uses AKIAABCDEFGHIJKLMNOP']\n", "credential-in-contract"},
		{"assigned secret", "scope: workspace\n", "scope: workspace\n  limitations: ['password: hunter22hunter']\n", "credential-in-contract"},
		{"sql with a customer literal", "scope: workspace\n", "scope: workspace\n  limitations: [\"SELECT * FROM movements WHERE account = '4417123456789113'\"]\n", "sql-statement"},
		{"destructive sql", "scope: workspace\n", "scope: workspace\n  limitations: ['DROP TABLE movements; DELETE FROM x WHERE 1=1']\n", "sql-statement"},
		{"customer email", "scope: workspace\n", "scope: workspace\n  limitations: ['ask jane.doe@bank.example']\n", "customer-literal"},
		{"account number", "scope: workspace\n", "scope: workspace\n  limitations: ['account 123456789012']\n", "customer-literal"},
		{"iban", "scope: workspace\n", "scope: workspace\n  limitations: ['pays DE89370400440532013000']\n", "customer-literal"},
		{"raw rows", "scope: workspace\n", "scope: workspace\n  limitations: ['[{\"eventId\": \"abc\", \"amount\": 12}]']\n", "raw-rows"},
		{"executable template", "scope: workspace\n", "scope: workspace\n  limitations: ['run {{ shell }} first']\n", "executable-template"},
		{"shell substitution", "scope: workspace\n", "scope: workspace\n  limitations: ['use $(whoami)']\n", "executable-template"},
		{"example with a real value", "last_reviewed: 2026-11-24\n", "last_reviewed: 2026-11-24\n  examples:\n    - {name: lookup, parameters: {event_id: 7f3a9c1e-1111-4444-aaaa-123456789abc}}\n", "customer-literal"},
		{"example with an unknown parameter", "last_reviewed: 2026-11-24\n", "last_reviewed: 2026-11-24\n  examples:\n    - {name: lookup, parameters: {account: '<account-id>'}}\n", "invalid-example"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, kafkaPage, c.old, c.repl)), registry(), policy())
			if !codes(r)[c.code] {
				t.Fatalf("want %s, got %v", c.code, r.Diagnostics)
			}
			for _, d := range r.Diagnostics {
				for _, leaked := range []string{"user:pw", "AKIA", "hunter22", "4417123456789113", "jane.doe", "DE89370400440532013000", "7f3a9c1e"} {
					if strings.Contains(d.Message, leaked) {
						t.Fatalf("diagnostic echoes a value: %s", d.Message)
					}
				}
			}
		})
	}
	t.Run("a placeholder example is fine", func(t *testing.T) {
		text := mutate(t, kafkaPage, "last_reviewed: 2026-11-24\n", "last_reviewed: 2026-11-24\n  examples:\n    - {name: lookup, parameters: {event_id: '<event-id>'}}\n")
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", text), registry(), policy())
		if r.Failed() {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("a pinned git revision is not a customer literal", func(t *testing.T) {
		text := mutate(t, kafkaPage, "revision: fixture-revision", "revision: '1234567890123456789012345678901234567890'")
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", text), registry(), policy())
		if r.Failed() {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
}

func TestParameterSchemaSubsetIsBounded(t *testing.T) {
	obj := func(props string) string {
		return "parameter_schema: {type: object, properties: {" + props + "}, additionalProperties: false}"
	}
	old := "parameter_schema: {type: object, properties: {event_id: {type: string}}, required: [event_id], additionalProperties: false}"
	cases := []struct {
		name, schema, code string
	}{
		{"ref", obj("event_id: {$ref: '#/defs/x'}"), "schema-keyword"},
		{"one of", obj("event_id: {oneOf: [{type: string}]}"), "schema-keyword"},
		{"default value", obj("event_id: {type: string, default: abc}"), "schema-keyword"},
		{"const value", obj("event_id: {type: string, const: abc}"), "schema-keyword"},
		{"pattern", obj("event_id: {type: string, pattern: '.*'}"), "schema-keyword"},
		{"open object", "parameter_schema: {type: object, properties: {event_id: {type: string}}}", "schema-additional-properties"},
		{"open object explicit", "parameter_schema: {type: object, properties: {event_id: {type: string}}, additionalProperties: true}", "schema-additional-properties"},
		{"no properties", "parameter_schema: {type: object, additionalProperties: false}", "schema-properties"},
		{"root not an object", "parameter_schema: {type: string}", "schema-type"},
		{"unknown type", obj("event_id: {type: money}"), "schema-type"},
		{"free form sql", obj("sql: {type: string}"), "free-form-parameter"},
		{"free form query", obj("query: {type: string}"), "free-form-parameter"},
		{"url parameter", obj("endpoint: {type: string}"), "free-form-parameter"},
		{"rows parameter", obj("rows: {type: string}"), "raw-rows"},
		{"enum with a record", obj("event_id: {type: string, enum: [alice@bank.example]}"), "schema-enum"},
		{"enum with long digits", obj("event_id: {type: string, enum: ['a1234567890123']}"), "customer-literal"},
		{"huge max length", obj("event_id: {type: string, maxLength: 999999}"), "schema-bound"},
		{"unbounded array", obj("ids: {type: array, items: {type: string}}"), "schema-bound"},
		{"nested array of objects", obj("ids: {type: array, maxItems: 5, items: {type: object}}"), "schema-type"},
		{"required is undefined", "parameter_schema: {type: object, properties: {event_id: {type: string}}, required: [other], additionalProperties: false}", "schema-required"},
		{"bad property name", obj("'event id': {type: string}"), "schema-property-name"},
		{"description with a url", obj("event_id: {type: string, description: 'see https://x.example/a'}"), "url-not-allowed"},
		{"keyword for another type", obj("event_id: {type: boolean, maxLength: 4}"), "schema-keyword"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, kafkaPage, old, c.schema)), registry(), policy())
			if !codes(r)[c.code] {
				t.Fatalf("want %s, got %v", c.code, r.Diagnostics)
			}
		})
	}
	t.Run("depth", func(t *testing.T) {
		deep := obj("a: {type: object, properties: {b: {type: object, properties: {c: {type: object, properties: {d: {type: string}}, additionalProperties: false}}, additionalProperties: false}}, additionalProperties: false}")
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, kafkaPage, old, deep)), registry(), policy())
		if !codes(r)["schema-depth"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("size", func(t *testing.T) {
		var props []string
		for i := 0; i < 30; i++ {
			props = append(props, fmt.Sprintf("p%d: {type: string}", i))
		}
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, kafkaPage, old, obj(strings.Join(props, ", ")))), registry(), policy())
		if !codes(r)["schema-size"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("a rich valid subset", func(t *testing.T) {
		rich := "parameter_schema: {type: object, properties: {event_id: {type: string, maxLength: 64, description: Event id.}, kind: {type: string, enum: [created, settled]}, limit: {type: integer, minimum: 1, maximum: 50}, since: {type: string, format: date-time}, ids: {type: array, maxItems: 10, items: {type: string}}, live: {type: boolean}}, required: [event_id], additionalProperties: false}"
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, kafkaPage, old, rich)), registry(), policy())
		if r.Failed() {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
}

func TestProviderSpecificRequirements(t *testing.T) {
	t.Run("grpc needs an operation", func(t *testing.T) {
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, grpcPage, "    operation: acme.ledger.v1.Ledger/GetEntry\n", "")), registry(), policy())
		if !codes(r)["missing-operation"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("grpc operation must be service/method", func(t *testing.T) {
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, grpcPage, "acme.ledger.v1.Ledger/GetEntry", "acme.ledger.v1.Ledger/DeleteEntry")), registry(), policy())
		if !codes(r)["destructive-access"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("temporal needs a query name", func(t *testing.T) {
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, temporalPage, "    operation: get_transfer_status\n", "")), registry(), policy())
		if !codes(r)["missing-operation"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("kafka needs a schema and a resource id that is one topic", func(t *testing.T) {
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", mutate(t, kafkaPage, "resource_id: movement.lifecycle.v2", "resource_id: 'movement lifecycle'")), registry(), policy())
		if !codes(r)["source-ref-invalid"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("an http operation is a GET or HEAD", func(t *testing.T) {
		page := mutate(t, kafkaPage, "provider: kafka", "provider: http")
		page = mutate(t, page, "tool: kafka.consume", "tool: http.get")
		page = mutate(t, page, "required_permissions: [topic-read]", "required_permissions: [http-read]\n    operation: GET /v1/movements/{event_id}")
		page = mutate(t, page, "resource_id: movement.lifecycle.v2", "resource_id: movements-api")
		page = mutate(t, page, "checks: [schema-match]", "checks: [result-shape]")
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", page), registry(), policy())
		if r.Failed() {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
		post := mutate(t, page, "GET /v1/movements/{event_id}", "POST /v1/movements")
		if r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", post), registry(), policy()); !codes(r)["invalid-operation"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("other needs an operator registered read-only tool", func(t *testing.T) {
		page := mutate(t, kafkaPage, "provider: kafka", "provider: other")
		page = mutate(t, page, "tool: kafka.consume", "tool: bank.lookup")
		page = mutate(t, page, "required_permissions: [topic-read]", "required_permissions: [lookup-read]\n    operation: find_movement")
		page = mutate(t, page, "checks: [schema-match]", "checks: [result-shape]")
		if r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", page), registry(), policy()); !codes(r)["invalid-tool"] {
			t.Fatalf("an unregistered tool must be refused: %v", r.Diagnostics)
		}
		pol := policy()
		pol.OperatorTools = []dataaccess.Tool{{Name: "bank.lookup", Provider: "other", Permissions: []string{"lookup-read"}}}
		if err := pol.Check(); err != nil {
			t.Fatal(err)
		}
		if r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", page), registry(), pol); r.Failed() {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("operator tools cannot register a write", func(t *testing.T) {
		for _, tool := range []dataaccess.Tool{
			{Name: "bank.delete", Provider: "other", Permissions: []string{"lookup-read"}},
			{Name: "bank.lookup", Provider: "other", Permissions: []string{"lookup-write"}},
			{Name: "bank.lookup", Provider: "kafka", Permissions: []string{"topic-read"}},
			{Name: "bank.lookup", Provider: "other", Permissions: []string{"admin"}},
		} {
			if err := (dataaccess.Policy{OperatorTools: []dataaccess.Tool{tool}}).Check(); err == nil {
				t.Fatalf("tool %+v was accepted", tool)
			}
		}
	})
}

func TestReviewDatesAndStaleness(t *testing.T) {
	due := func(d string) string { return mutate(t, kafkaPage, "review_due: 2027-02-24", "review_due: "+d) }
	t.Run("overdue inside the grace period warns and stays valid", func(t *testing.T) {
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", due("2026-11-27")), registry(), policy())
		if r.Failed() {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
		warned := false
		for _, d := range r.Diagnostics {
			warned = warned || strings.Contains(d.Message, "[review-overdue]")
		}
		if !warned {
			t.Fatalf("no stale warning: %v", r.Diagnostics)
		}
	})
	t.Run("past the grace period it is not publishable", func(t *testing.T) {
		pol := policy()
		pol.ReviewGrace = 24 * time.Hour
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", due("2026-11-25")), registry(), pol)
		if !codes(r)["review-expired"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
	t.Run("a draft is not served and may be committed while reviewed", func(t *testing.T) {
		text := mutate(t, due("2026-01-30"), "status: stable", "status: draft")
		pol := policy()
		pol.ReviewGrace = 24 * time.Hour
		r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", text), registry(), pol)
		if r.Failed() {
			t.Fatalf("a draft's review state must not block: %v", r.Diagnostics)
		}
		// Content that must never be in a contract still blocks a draft.
		secret := mutate(t, text, "scope: workspace\n", "scope: workspace\n  limitations: ['password: hunter22hunter']\n")
		if r := dataaccess.CheckBundle(load(t, "data-access/p/a.md", secret), registry(), pol); !codes(r)["credential-in-contract"] {
			t.Fatalf("diagnostics = %v", r.Diagnostics)
		}
	})
}

func TestDataAccessPageWithoutContractIsRefused(t *testing.T) {
	bare := "---\ntype: DataAccess\ntitle: Where to query\nstatus: stable\n---\n\n# Query\n\nRead the outbox.\n"
	r := dataaccess.CheckBundle(load(t, "events/movement-query.md", bare), registry(), policy())
	if !r.Failed() || !codes(r)["missing-contract"] || len(r.Contracts) != 0 {
		t.Fatalf("a DataAccess page without a contract was accepted: %+v", r)
	}
	alias := mutate(t, kafkaPage, "type: DataAccess", "type: data-access")
	if ra := dataaccess.CheckBundle(load(t, "x.md", alias), registry(), policy()); !codes(ra)["wrong-type"] {
		t.Fatalf("the data-access spelling is not a DataAccess page: %v", ra.Diagnostics)
	}
	wrong := mutate(t, kafkaPage, "type: DataAccess", "type: Concept")
	if rr := dataaccess.CheckBundle(load(t, "x.md", wrong), registry(), policy()); !codes(rr)["wrong-type"] {
		t.Fatalf("diagnostics = %v", rr.Diagnostics)
	}
}

func TestParseRejectsHostileShapes(t *testing.T) {
	cases := map[string]any{
		"not a mapping": []any{"a"},
		"wrong type":    map[string]any{"schema_version": "one"},
		"deep":          nest(40),
		"non string key": map[any]any{
			1: "x",
		},
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, f := dataaccess.Parse(raw); len(dataaccess.Errors(f)) == 0 {
				t.Fatal("hostile input was accepted")
			}
		})
	}
	big := map[string]any{"id": strings.Repeat("a", 5000)}
	if _, f := dataaccess.Parse(big); len(f) == 0 {
		t.Fatal("an oversized string was accepted")
	}
}

func nest(n int) any {
	var v any = "x"
	for i := 0; i < n; i++ {
		v = map[string]any{"a": v}
	}
	return v
}

func TestRenderedPageRoundTripsAndKeepsTheContract(t *testing.T) {
	concept, _, ok := okf.ParseConcept("a.md", []byte(kafkaPage), now)
	if !ok {
		t.Fatal("fixture is not a concept")
	}
	c, has, f := dataaccess.FromConcept(concept)
	if !has || len(f) != 0 {
		t.Fatalf("has=%v findings=%v", has, f)
	}
	text, err := dataaccess.Render(dataaccess.Page{Title: "Read movement lifecycle events", Description: "Contract.", Status: "stable",
		GeneratedBy: "curator:data-access", GeneratedAt: "2026-11-30T00:00:00Z",
		Sources: []dataaccess.PageSource{{ID: "contract-src", Resource: srcURL, Title: "movement-lifecycle-event.avsc"}}, Contract: c})
	if err != nil {
		t.Fatal(err)
	}
	again := load(t, "data-access/payments/movement-lifecycle-events.md", text)
	r := dataaccess.CheckBundle(again, registry(), policy())
	if r.Failed() || len(r.Contracts) != 1 {
		t.Fatalf("rendered page is invalid: %v\n%s", r.Diagnostics, text)
	}
	if !dataaccess.SameAccess(c, r.Contracts[0].Contract) {
		t.Fatal("the rendered contract differs from the source contract")
	}
	if text2, _ := dataaccess.Render(dataaccess.Page{Title: "Read movement lifecycle events", Description: "Contract.", Status: "stable",
		GeneratedBy: "curator:data-access", GeneratedAt: "2026-11-30T00:00:00Z",
		Sources: []dataaccess.PageSource{{ID: "contract-src", Resource: srcURL, Title: "movement-lifecycle-event.avsc"}}, Contract: c}); text2 != text {
		t.Fatal("rendering is not deterministic")
	}
	start, end, ok := dataaccess.Block(text, "data_access")
	if !ok || !strings.HasPrefix(text[start:], "data_access:") || strings.Contains(text[start:end], "\n---") {
		t.Fatalf("block range is wrong: %q", text[start:end])
	}
	if strings.Contains(dataaccess.StripBlock(text, "data_access"), "kafka.consume") {
		t.Fatal("the contract block was not stripped")
	}
	// A body line that looks like the block is never exempted.
	body := "---\ntype: Concept\ntitle: x\n---\n\ndata_access:\n  tool: kafka.consume\n"
	if dataaccess.StripBlock(body, "data_access") != body {
		t.Fatal("a body line was treated as frontmatter")
	}
	// A page saved with a byte order mark is read as the bundle reader reads
	// it, and the range is an offset into the stored bytes.
	bom := "\ufeff" + text
	start, end, ok = dataaccess.Block(bom, "data_access")
	if !ok || bom[start:end] != text[start-3:end-3] {
		t.Fatalf("block range with a byte order mark is wrong: %v %q", ok, bom[start:end])
	}
	if stripped := dataaccess.StripBlock(bom, "data_access"); !strings.HasPrefix(stripped, "\ufeff---\n") || strings.Contains(stripped, "kafka.consume") {
		t.Fatalf("the contract block was not stripped from a page with a byte order mark:\n%s", stripped)
	}
}
