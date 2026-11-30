package publication

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/jackc/pgx/v5"
)

const contractPath = "data-access/payments/pipeline-events.md"

// contractFile is a structured data-access page that cites the policy source.
func contractFile(connection, citedResource, review string) string {
	return `---
type: DataAccess
title: Read pipeline events
description: How to read pipeline events from the topic.
status: stable
sources:
  - id: policy-src
    resource: ` + citedResource + `
data_access:
  schema_version: 1
  id: pipeline-events
  domain: payments
  owner: payments-platform
  provider: kafka
  source_ref: {connection_id: ` + connection + `, resource_id: pipeline.events.v1}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: payments-read-policy
    required_permissions: [topic-read]
    parameter_schema: {type: object, properties: {event_id: {type: string}}, required: [event_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: pipeline-events-avro, revision: fixture-revision, checks: [schema-match]}
  scope: workspace
  classification: workspace-shareable
  sources: [policy-src]
  last_reviewed: 2026-11-24
  review_due: ` + review + `
---

# Read pipeline events
`
}

var pushes atomic.Int64

// push commits a tree and runs the queue once. It returns the error Process
// returns and the reason of the newest rejected receipt for the head.
func (f *controlFixture) push(t *testing.T, mutate func(map[string]string)) (string, error) {
	t.Helper()
	ctx := context.Background()
	files := f.forge.Files()
	mutate(files)
	head := f.forge.HumanCommit(files)
	if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "push", DeliveryID: fmt.Sprintf("kf32-%d", pushes.Add(1))}); err != nil {
		t.Fatal(err)
	}
	done, err := f.svc.Process(ctx)
	if !done {
		t.Fatalf("queue did not process the push: %v", err)
	}
	var reason string
	_ = f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT reason FROM publication_receipts WHERE workspace_id=$1 AND git_sha=$2 AND outcome='rejected' ORDER BY created_at DESC LIMIT 1`,
			f.svc.Workspace, head).Scan(&reason)
	})
	return reason, err
}

// 32-D and 32-F: a contract that passes the full candidate gate is served with
// its typed metadata, the active revision and its provenance, and the source
// decision withdraws it. Revoking the source it names withdraws the contract at
// the next read while unrelated knowledge keeps being served.
func Test32DPublishedContractIsServedAndWithdrawnWithItsSource(t *testing.T) {
	// The page is in the bootstrap tree. The next release is installed with
	// source enforcement on, which re-validates it against the registry and
	// writes its reverse links.
	f := sourceFixtureWith(t, map[string]string{contractPath: contractFile("policy", policyLoc, "2036-11-24")})
	ctx := context.Background()
	base := f.baseline(t)
	uri := "kb://release/data-access/payments/pipeline-events"
	item, err := f.svc.Index.Get(ctx, f.svc.Workspace, uri, "")
	if err != nil {
		t.Fatal(err)
	}
	if item.Revision != base.SHA || item.ItemType != "data-access" || item.DataAccess == nil {
		t.Fatalf("item = %+v", item.Hit)
	}
	da := item.DataAccess
	if da.ID != "pipeline-events" || da.Provider != "kafka" || da.Access.Tool != "kafka.consume" || da.Access.Mode != "read-only" ||
		da.SourceRef.ConnectionID != "policy" || da.Status != "stable" || da.Notice == "" {
		t.Fatalf("contract = %+v", da)
	}
	if len(item.Sources) != 1 || item.Sources[0] != policyLoc || !strings.Contains(item.Body, "Read pipeline events") {
		t.Fatalf("provenance = %v body=%q", item.Sources, item.Body)
	}
	byType, err := f.svc.Index.Search(ctx, f.svc.Workspace, "pipeline events payments kafka", "data-access", 5)
	if err != nil || len(byType) != 1 || byType[0].URI != uri || byType[0].DataAccess == nil {
		t.Fatalf("typed search = %+v %v", byType, err)
	}
	// Reverse links name the source twice: the cited resource and the contract's
	// own source_ref, so revocation can find the item either way.
	links, err := f.store().LinksFor(ctx, base.ReleaseID, uri)
	if err != nil {
		t.Fatal(err)
	}
	locations := map[string]bool{}
	for _, l := range links {
		locations[l.SourceID+"|"+l.Location] = true
	}
	if !locations["policy|"+policyLoc] || !locations["policy|"+sources.ContractLocation("pipeline.events.v1")] {
		t.Fatalf("links = %v", locations)
	}

	f.revoke(t, sources.RevokeRequest{SourceID: "policy", Kind: sources.KindSourceDenied, Reason: "provider-denied", Actor: "source-sync", Purge: true})
	if _, err := f.svc.Index.Get(ctx, f.svc.Workspace, uri, ""); !errors.Is(err, index.ErrNotFound) {
		t.Fatalf("a revoked source's contract was served: %v", err)
	}
	gone, err := f.svc.Index.Search(ctx, f.svc.Workspace, "pipeline events payments kafka", "data-access", 5)
	if err != nil || len(gone) != 0 {
		t.Fatalf("typed search after revocation = %+v %v", gone, err)
	}
	if err := f.get("kb://release/beta"); err != nil {
		t.Fatalf("unrelated knowledge was withdrawn: %v", err)
	}
}

// 32-B and 32-D: the candidate gate refuses a contract whose source_ref is not a
// registered, shareable source of this workspace, and one whose connection is
// not the one its cited source belongs to. Nothing is promoted.
func Test32BGateRefusesUnregisteredOrNonShareableSourceRef(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T, f *controlFixture)
		connection string
		cited      string
	}{
		{"unregistered connection", func(*testing.T, *controlFixture) {}, "ghost-source", policyLoc},
		{"connection that is not the cited source", func(*testing.T, *controlFixture) {}, "other", policyLoc},
		{"connection that is not shareable", func(t *testing.T, f *controlFixture) {
			if err := f.admin.WithWorkspace(context.Background(), f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE source_connections SET workspace_shareable=false WHERE workspace_id=$1 AND source_id='other'`, f.svc.Workspace)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}, "other", otherLoc},
		{"cited resource no source covers", func(*testing.T, *controlFixture) {}, "policy", "github://stranger/repo/file.md"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := sourceFixture(t)
			c.setup(t, f)
			before := f.baseline(t)
			reason, err := f.push(t, func(files map[string]string) {
				files[contractPath] = contractFile(c.connection, c.cited, "2036-11-24")
				delete(files, "beta.md") // beta cites `other`: keep the rejection about the contract
			})
			if !errors.Is(err, ErrRejected) || reason != "data-access-invalid" {
				t.Fatalf("err=%v reason=%q", err, reason)
			}
			if after := f.baseline(t); after.SHA != before.SHA || after.ReleaseID != before.ReleaseID {
				t.Fatalf("a rejected candidate moved the pointer: %+v", after)
			}
		})
	}
}

// 32-B and 32-C: structure, content and review state are checked at publication
// whatever the registry says. These do not depend on the source decision.
func Test32BGateRefusesInvalidContractContent(t *testing.T) {
	cases := map[string]string{
		"write mode":      strings.Replace(contractFile("policy", policyLoc, "2036-11-24"), "mode: read-only", "mode: read-write", 1),
		"credential":      strings.Replace(contractFile("policy", policyLoc, "2036-11-24"), "payments-read-policy", "env:KAFKA_PASSWORD", 1),
		"expired review":  contractFile("policy", policyLoc, "2026-01-01"),
		"unknown field":   strings.Replace(contractFile("policy", policyLoc, "2036-11-24"), "  scope: workspace\n", "  scope: workspace\n  cache_ttl: 60\n", 1),
		"restricted data": strings.Replace(contractFile("policy", policyLoc, "2036-11-24"), "workspace-shareable", "restricted", 1),
	}
	for name, page := range cases {
		t.Run(name, func(t *testing.T) {
			f := sourceFixture(t)
			reason, err := f.push(t, func(files map[string]string) { files[contractPath] = page })
			if !errors.Is(err, ErrRejected) || reason != "data-access-invalid" {
				t.Fatalf("err=%v reason=%q", err, reason)
			}
		})
	}
	t.Run("duplicate id", func(t *testing.T) {
		f := sourceFixture(t)
		reason, err := f.push(t, func(files map[string]string) {
			files[contractPath] = contractFile("policy", policyLoc, "2036-11-24")
			files["data-access/other/copy.md"] = contractFile("policy", policyLoc, "2036-11-24")
		})
		if !errors.Is(err, ErrRejected) || reason != "data-access-invalid" {
			t.Fatalf("err=%v reason=%q", err, reason)
		}
	})
}
