package index_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/jackc/pgx/v5"
)

const daSrc = "https://github.com/acme/contracts/blob/8e6680d683ac728f0f089bd60e4a96576ab4ed45/contracts/avro/movement.avsc"

func day(offset int) string { return time.Now().UTC().AddDate(0, 0, offset).Format("2006-01-02") }

// page renders a structured contract page. The review window is relative to
// today so the tests do not rot.
func page(id, domain, provider, tool, perm, resource, operation, status, reviewed, due string) string {
	op := ""
	if operation != "" {
		op = "\n    operation: " + operation
	}
	check := "schema-match"
	return `---
type: DataAccess
title: Contract ` + id + `
description: Access contract ` + id + ` for ` + domain + `.
status: ` + status + `
sources:
  - id: contract-src
    resource: ` + daSrc + `
data_access:
  schema_version: 1
  id: ` + id + `
  domain: ` + domain + `
  owner: ` + domain + `-team
  provider: ` + provider + `
  source_ref: {connection_id: banking-contracts, resource_id: ` + resource + `}
  access:
    tool: ` + tool + `
    mode: read-only
    auth_ref: ` + domain + `-read-policy
    required_permissions: [` + perm + `]` + op + `
    parameter_schema: {type: object, properties: {item_id: {type: string}}, required: [item_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: ` + id + `-contract, revision: fixture-revision, checks: [` + check + `]}
  scope: workspace
  classification: workspace-shareable
  sources: [contract-src]
  last_reviewed: ` + reviewed + `
  review_due: ` + due + `
---

# Contract ` + id + `
`
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	files["index.md"] = "---\nokf_version: \"0.3\"\nx-akf-uri-prefix: kb://da\n---\n# DA\n"
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func daFixture(t *testing.T, ws string, files map[string]string) (*index.Service, string) {
	t.Helper()
	admin, app := testutil.OpenMigrated(t)
	reset(t, ws)
	root := writeTree(t, files)
	mustWorkspace(t, admin, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "k", KnowledgeRoot: root})
	svc := index.NewFixture(app)
	if err := svc.Reindex(context.Background(), ws, "da-sha", root); err != nil {
		t.Fatal(err)
	}
	return svc, root
}

func standardTree() map[string]string {
	return map[string]string{
		"data-access/payments/movement-events.md": page("movement-events", "payments", "kafka", "kafka.consume", "topic-read", "movement.lifecycle.v2", "", "stable", day(-10), day(80)),
		"data-access/ledger/ledger-entry.md":      page("ledger-entry", "ledger", "grpc", "grpc.call", "grpc-read", "ledger-service", "acme.ledger.v1.Ledger/GetEntry", "stable", day(-10), day(80)),
		"data-access/payments/transfer-status.md": page("transfer-status", "payments", "temporal", "temporal.query", "workflow-query", "transfer-workflow", "get_transfer_status", "stable", day(-10), day(80)),
		"notes/legacy-query.md":                   "---\ntype: DataAccess\ntitle: Legacy advisory query guide\nstatus: stable\n---\n\n# Legacy\n\nRead the warehouse table for ledger lookups.\n",
		"notes/plain.md":                          "---\ntype: Note\ntitle: Plain note about movement and ledger lookups\nstatus: stable\n---\n\nMovement and ledger lookups are described elsewhere.\n",
	}
}

// 32-A: contracts of different domains, providers and resources coexist at
// their own URIs and retrieve independently by domain, resource, identifier
// and type. The type filter returns data-access items only.
func Test32ARetrieveEachContractIndependently(t *testing.T) {
	ctx := context.Background()
	svc, _ := daFixture(t, "da-a", standardTree())

	uris := func(query, typ string) []string {
		t.Helper()
		hits, err := svc.Search(ctx, "da-a", query, typ, 10)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, h := range hits {
			out = append(out, strings.TrimPrefix(h.URI, "kb://da/"))
		}
		return out
	}
	one := func(query, want string) {
		t.Helper()
		got := uris(query, "data-access")
		if len(got) == 0 || got[0] != want {
			t.Fatalf("%q -> %v, want first %s", query, got, want)
		}
	}
	one("movement.lifecycle.v2", "data-access/payments/movement-events")
	one("ledger-service", "data-access/ledger/ledger-entry")
	one("transfer-workflow", "data-access/payments/transfer-status")
	one("kafka.consume", "data-access/payments/movement-events")
	one("grpc.call", "data-access/ledger/ledger-entry")
	one("ledger-entry-contract", "data-access/ledger/ledger-entry")

	// A shared domain finds both of its contracts and no other domain's.
	payments := uris("payments", "data-access")
	if len(payments) != 2 {
		t.Fatalf("payments domain -> %v", payments)
	}
	for _, u := range payments {
		if strings.Contains(u, "ledger") {
			t.Fatalf("another domain's contract matched: %v", payments)
		}
	}
	// The type filter separates contracts from prose that mentions the same words.
	for _, u := range uris("movement ledger lookups", "data-access") {
		if strings.Contains(u, "notes/plain") {
			t.Fatalf("a concept leaked through the data-access filter: %s", u)
		}
	}
	for _, u := range uris("movement ledger lookups", "concept") {
		if strings.Contains(u, "data-access") {
			t.Fatalf("a contract leaked through the concept filter: %s", u)
		}
	}
	// No contract is at a fixed path.
	for _, u := range uris("contract", "data-access") {
		if strings.HasSuffix(u, "events/data-access") {
			t.Fatalf("fixed path resurfaced: %s", u)
		}
	}
}

// 32-D: get returns the Markdown, the active revision, provenance and the typed
// safe metadata. The typed field is rebuilt from the validated contract.
func Test32DGetReturnsActiveRevisionProvenanceAndTypedMetadata(t *testing.T) {
	ctx := context.Background()
	svc, _ := daFixture(t, "da-d", standardTree())
	item, err := svc.Get(ctx, "da-d", "kb://da/data-access/ledger/ledger-entry", "")
	if err != nil {
		t.Fatal(err)
	}
	if item.Revision != "da-sha" || item.ItemType != "data-access" || !strings.Contains(item.Body, "Contract ledger-entry") {
		t.Fatalf("item = %+v", item)
	}
	if len(item.Sources) != 1 || item.Sources[0] != daSrc {
		t.Fatalf("provenance = %v", item.Sources)
	}
	da := item.DataAccess
	if da == nil || da.ID != "ledger-entry" || da.Provider != "grpc" || da.Access.Tool != "grpc.call" || da.Access.Operation != "acme.ledger.v1.Ledger/GetEntry" ||
		da.Access.Mode != "read-only" || da.SourceRef.ConnectionID != "banking-contracts" || da.Classification != "workspace-shareable" ||
		da.Freshness.Strategy != "query-at-runtime" || da.Status != "stable" || da.Notice != dataaccess.Notice || da.ReviewOverdue {
		t.Fatalf("contract = %+v", da)
	}
	if props, _ := da.Access.ParameterSchema["properties"].(map[string]any); props["item_id"] == nil {
		t.Fatalf("parameter schema = %v", da.Access.ParameterSchema)
	}
	// The wire form is a separate structured field next to the Markdown.
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if _, ok := wire["data_access"].(map[string]any); !ok || wire["body"] == nil || wire["revision"] != "da-sha" {
		t.Fatalf("wire = %s", raw)
	}
	if strings.Contains(string(raw), "Provenance") || strings.Contains(string(raw), "provenance") {
		t.Fatalf("page-internal state leaked into the wire form: %s", raw)
	}
	// An explicit revision that is not active is not readable.
	if _, err := svc.Get(ctx, "da-d", "kb://da/data-access/ledger/ledger-entry", "other-sha"); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("a non-active revision was readable: %v", err)
	}
}

// 32-C: a legacy DataAccess page keeps being found, but as advice. It has no
// typed contract and says so.
func Test32CLegacyPageIsAdvisoryAndNotAValidatedContract(t *testing.T) {
	ctx := context.Background()
	svc, _ := daFixture(t, "da-c", standardTree())
	item, err := svc.Get(ctx, "da-c", "kb://da/notes/legacy-query", "")
	if err != nil {
		t.Fatal(err)
	}
	if item.ItemType != "data-access" || item.DataAccess != nil {
		t.Fatalf("a legacy page was presented as a structured contract: %+v", item)
	}
	found := false
	for _, w := range item.Warnings {
		found = found || w == "legacy-unstructured"
	}
	if !found {
		t.Fatalf("warnings = %v", item.Warnings)
	}
	hits, err := svc.Search(ctx, "da-c", "legacy advisory query guide", "data-access", 5)
	if err != nil || len(hits) == 0 || hits[0].URI != "kb://da/notes/legacy-query" || hits[0].DataAccess != nil {
		t.Fatalf("hits = %+v %v", hits, err)
	}
}

// 32-D: a contract of another workspace is not readable and not searchable,
// and a workspace's own contract is not visible from the other.
func Test32DContractsAreWorkspaceIsolated(t *testing.T) {
	ctx := context.Background()
	svc, _ := daFixture(t, "da-iso-a", standardTree())
	_, app := testutil.OpenMigrated(t)
	admin, _ := testutil.OpenMigrated(t)
	reset(t, "da-iso-b")
	rootB := writeTree(t, map[string]string{
		"data-access/secretco/vault-audit.md": page("vault-audit", "secretco", "observability", "observability.query", "signal-read", "audit-signals", "vault_audit_events", "stable", day(-5), day(60)),
	})
	mustWorkspace(t, admin, postgres.Workspace{ID: "da-iso-b", DisplayName: "b", KnowledgeRepo: "k", KnowledgeRoot: rootB})
	other := index.NewFixture(app)
	if err := other.Reindex(ctx, "da-iso-b", "iso-b-sha", rootB); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Get(ctx, "da-iso-a", "kb://da/data-access/secretco/vault-audit", ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("another workspace's contract was readable: %v", err)
	}
	if hits, err := svc.Search(ctx, "da-iso-a", "audit-signals vault_audit_events", "data-access", 10); err != nil || len(hits) != 0 {
		t.Fatalf("cross-workspace hits: %+v %v", hits, err)
	}
	if hits, err := other.Search(ctx, "da-iso-b", "movement.lifecycle.v2", "data-access", 10); err != nil || len(hits) != 0 {
		t.Fatalf("workspace b saw workspace a's contract: %+v %v", hits, err)
	}
	if _, err := other.Get(ctx, "da-iso-b", "kb://da/data-access/secretco/vault-audit", ""); err != nil {
		t.Fatalf("a workspace cannot read its own contract: %v", err)
	}
}

// 32-D: a contract that is not shareable, not workspace scoped or past its
// review window is not served even though it is in the published tree. The
// check runs in the read statement, independently of publication.
func Test32DReadTimeScopeAndReviewAreCheckedIndependently(t *testing.T) {
	ctx := context.Background()
	svc, _ := daFixture(t, "da-rt", standardTree())
	uri := "kb://da/data-access/payments/movement-events"
	if _, err := svc.Get(ctx, "da-rt", uri, ""); err != nil {
		t.Fatal(err)
	}
	admin, _ := testutil.OpenMigrated(t)
	tamper := func(sql string) {
		t.Helper()
		if err := admin.WithWorkspace(ctx, "da-rt", func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, "da-rt")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	denied := func(why string) {
		t.Helper()
		if _, err := svc.Get(ctx, "da-rt", uri, ""); !errors.Is(err, index.ErrNotFound) {
			t.Fatalf("%s: get = %v", why, err)
		}
		hits, err := svc.Search(ctx, "da-rt", "movement.lifecycle.v2", "data-access", 10)
		if err != nil || len(hits) != 0 {
			t.Fatalf("%s: search = %+v %v", why, hits, err)
		}
	}
	restore := func() {
		tamper(`UPDATE knowledge_items SET metadata = jsonb_set(jsonb_set(metadata,'{data_access,classification}','"workspace-shareable"'),'{data_access,scope}','"workspace"') WHERE workspace_id=$1 AND uri LIKE '%movement-events'`)
		tamper(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{data_access_expires_at}', to_jsonb(to_char(now()+interval '30 days','YYYY-MM-DD"T"HH24:MI:SS"Z"'))) WHERE workspace_id=$1 AND uri LIKE '%movement-events'`)
	}
	tamper(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{data_access,classification}','"restricted"') WHERE workspace_id=$1 AND uri LIKE '%movement-events'`)
	denied("restricted classification")
	restore()
	tamper(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{data_access,scope}','"team"') WHERE workspace_id=$1 AND uri LIKE '%movement-events'`)
	denied("non-workspace scope")
	restore()
	tamper(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{data_access_expires_at}', to_jsonb(to_char(now()-interval '1 day','YYYY-MM-DD"T"HH24:MI:SS"Z"'))) WHERE workspace_id=$1 AND uri LIKE '%movement-events'`)
	denied("review expired")
	restore()
	tamper(`UPDATE knowledge_items SET metadata = metadata - 'data_access_expires_at' WHERE workspace_id=$1 AND uri LIKE '%movement-events'`)
	denied("a contract with no review expiry fails closed")
	restore()
	if _, err := svc.Get(ctx, "da-rt", uri, ""); err != nil {
		t.Fatalf("restored contract: %v", err)
	}
	// A stored contract that does not decode is not served rather than served bare.
	tamper(`UPDATE knowledge_items SET metadata = jsonb_set(metadata,'{data_access,surprise}','1') WHERE workspace_id=$1 AND uri LIKE '%movement-events'`)
	denied("a stored contract with an unknown field")
}

// 32-D: a contract inside the grace period after review_due is served with an
// explicit stale-review warning. It is not silently presented as fresh.
func Test32DOverdueReviewIsServedWithAWarning(t *testing.T) {
	ctx := context.Background()
	files := map[string]string{
		"data-access/payments/movement-events.md": page("movement-events", "payments", "kafka", "kafka.consume", "topic-read", "movement.lifecycle.v2", "", "stable", day(-60), day(-5)),
	}
	svc, _ := daFixture(t, "da-od", files)
	item, err := svc.Get(ctx, "da-od", "kb://da/data-access/payments/movement-events", "")
	if err != nil {
		t.Fatal(err)
	}
	warned := false
	for _, w := range item.Warnings {
		warned = warned || w == "contract-review-overdue"
	}
	if item.DataAccess == nil || !item.DataAccess.ReviewOverdue || !warned {
		t.Fatalf("overdue contract: warnings=%v contract=%+v", item.Warnings, item.DataAccess)
	}
}

// 32-B and 32-C: an invalid or incomplete contract can neither be indexed nor
// staged, so it can never become a candidate or a published item.
func Test32BInvalidContractIsNotIndexed(t *testing.T) {
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	reset(t, "da-bad")
	good := page("movement-events", "payments", "kafka", "kafka.consume", "topic-read", "movement.lifecycle.v2", "", "stable", day(-10), day(80))
	cases := map[string]string{
		"write mode":   strings.Replace(good, "mode: read-only", "mode: read-write", 1),
		"credential":   strings.Replace(good, "payments-read-policy", "env:KAFKA_PASSWORD", 1),
		"unknown tool": strings.Replace(good, "kafka.consume", "kafka.firehose", 1),
		"no provider":  strings.Replace(good, "  provider: kafka\n", "", 1),
	}
	root := writeTree(t, map[string]string{"data-access/ok.md": good})
	mustWorkspace(t, admin, postgres.Workspace{ID: "da-bad", DisplayName: "bad", KnowledgeRepo: "k", KnowledgeRoot: root})
	svc := index.NewFixture(app)
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			bad := writeTree(t, map[string]string{"data-access/bad.md": text})
			if err := svc.Stage(ctx, "da-bad", "bad-sha-"+strings.ReplaceAll(name, " ", "-"), bad); !errors.Is(err, index.ErrInvalidBundle) {
				t.Fatalf("stage: %v", err)
			}
			if err := svc.Reindex(ctx, "da-bad", "bad-reindex", bad); err == nil {
				t.Fatal("reindex accepted an invalid contract")
			}
		})
	}
	var rows int
	if err := admin.WithWorkspace(ctx, "da-bad", func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM knowledge_items WHERE workspace_id=$1`, "da-bad").Scan(&rows)
	}); err != nil || rows != 0 {
		t.Fatalf("rejected contracts left %d rows (err=%v)", rows, err)
	}
}

type countingTransport struct{ calls atomic.Int64 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return nil, errors.New("network is not allowed in retrieval")
}

// 32-E: retrieval makes no network or tool call, and what is stored holds the
// contract's metadata only: no URL, credential, row or customer value.
func Test32ERetrievalCallsNothingAndStoresNoSecretsOrRows(t *testing.T) {
	ctx := context.Background()
	counter := &countingTransport{}
	previous := http.DefaultTransport
	http.DefaultTransport = counter
	t.Cleanup(func() { http.DefaultTransport = previous })

	svc, _ := daFixture(t, "da-e", standardTree())
	for i := 0; i < 3; i++ {
		for _, query := range []string{"movement.lifecycle.v2", "ledger-service", "payments"} {
			if _, err := svc.Search(ctx, "da-e", query, "data-access", 10); err != nil {
				t.Fatal(err)
			}
		}
		for _, uri := range []string{"kb://da/data-access/payments/movement-events", "kb://da/data-access/ledger/ledger-entry", "kb://da/data-access/payments/transfer-status"} {
			if _, err := svc.Get(ctx, "da-e", uri, ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	if n := counter.calls.Load(); n != 0 {
		t.Fatalf("retrieval made %d HTTP calls", n)
	}
	admin, _ := testutil.OpenMigrated(t)
	var metas []string
	if err := admin.WithWorkspace(ctx, "da-e", func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT metadata::text FROM knowledge_items WHERE workspace_id=$1 AND item_type='data-access'`, "da-e")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m string
			if err := rows.Scan(&m); err != nil {
				return err
			}
			metas = append(metas, m)
		}
		return rows.Err()
	}); err != nil || len(metas) != 4 {
		t.Fatalf("metadata rows = %d err=%v", len(metas), err)
	}
	for _, m := range metas {
		for _, forbidden := range []string{"://" + "broker", "password", "secret", "token", "rows\":", "sql"} {
			if strings.Contains(strings.ToLower(strings.ReplaceAll(m, "acme/contracts", "")), forbidden) {
				t.Fatalf("stored metadata holds %q: %s", forbidden, m)
			}
		}
	}
}

// 32-C: the banking fixture page was migrated to structured metadata and stays
// retrievable by the question the evaluation suite asks and by its body.
func Test32CBankingFixtureMigratedKeepsRetrievalCompatible(t *testing.T) {
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	reset(t, "da-banking")
	root := filepath.Join(repoRoot(t), "examples/banking/fixture-knowledge")
	mustWorkspace(t, admin, postgres.Workspace{ID: "da-banking", DisplayName: "b", KnowledgeRepo: "k", KnowledgeRoot: root})
	svc := index.NewFixture(app)
	if err := svc.Reindex(ctx, "da-banking", "banking-sha", root); err != nil {
		t.Fatal(err)
	}
	hits, err := svc.Search(ctx, "da-banking", "where to query movement events", "data-access", 5)
	if err != nil || len(hits) == 0 || !strings.HasSuffix(hits[0].URI, "/events/movement-query") {
		t.Fatalf("hits = %+v %v", hits, err)
	}
	item, err := svc.Get(ctx, "da-banking", hits[0].URI, "")
	if err != nil {
		t.Fatal(err)
	}
	da := item.DataAccess
	if da == nil || da.ID != "movement-lifecycle-events" || da.Provider != "kafka" || da.SourceRef.ConnectionID != "distributed-systems" ||
		da.Access.Mode != "read-only" || !strings.Contains(item.Body, "Do not copy rows") {
		t.Fatalf("migrated page = %+v body=%q", da, item.Body)
	}
	// The registry the demo configuration describes accepts it.
	reg := dataaccess.StaticRegistry{
		Connections: map[string]dataaccess.SourceInfo{"distributed-systems": {ConnectionID: "distributed-systems", Allowed: true, Reason: "ok"}},
		Resources:   map[string]string{item.Sources[0]: "distributed-systems"},
	}
	if f := (dataaccess.Validator{}).Validate(withProvenance(da.Contract, item.Sources[0]), reg, dataaccess.Policy{}); len(dataaccess.Errors(f)) != 0 {
		t.Fatalf("findings = %v", f)
	}
}

func withProvenance(c dataaccess.Contract, resource string) dataaccess.Contract {
	c.Provenance = []dataaccess.SourceEntry{{ID: c.Sources[0], Resource: resource}}
	return c
}
