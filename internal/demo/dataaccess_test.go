package demo_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"
)

const (
	contractDescriptorPath = "contracts/data-access/movement.yaml"
	contractRevision       = "cccccccccccccccccccccccccccccccccccccccc"
	contractDescriptor     = `# Owners declare how agents read movement events.
data_access:
  id: movement-events
  domain: banking
  owner: banking-platform
  provider: kafka
  source_ref: {connection_id: distributed-systems, resource_id: movement-lifecycle-v1}
  access:
    tool: kafka.consume
    mode: read-only
    auth_ref: banking-events-read-policy
    required_permissions: [topic-read]
    parameter_schema: {type: object, properties: {event_id: {type: string}}, required: [event_id], additionalProperties: false}
  freshness: {strategy: query-at-runtime}
  validation: {contract_ref: movement-lifecycle-event.avsc, revision: fixture-revision, checks: [schema-match]}
`
)

// descriptorEvidence is the owner's descriptor as pinned evidence. The fixture
// workspace has no source registry, so it carries no source id.
func descriptorEvidence() curator.Evidence {
	return curator.Evidence{ID: "descriptor", Location: "github://dipjyotimetia/distributed-systems/" + contractDescriptorPath,
		Revision: contractRevision, Digest: curator.DigestOf(contractDescriptor), Classification: "contract", Content: contractDescriptor}
}

func (f *agenticFixture) contractDraft(ev curator.Evidence, mutate func(page string) string) map[string]any {
	block := ev.Content[strings.Index(ev.Content, "data_access:"):]
	resource := "https://github.com/dipjyotimetia/distributed-systems/blob/" + contractRevision + "/" + contractDescriptorPath
	var raw map[string]any
	if err := yamlDecode(block, &raw); err != nil {
		f.t.Fatal(err)
	}
	contract, findings := dataaccess.Parse(withAssigned(raw["data_access"].(map[string]any)))
	if len(findings) > 0 {
		f.t.Fatalf("descriptor does not parse: %v", findings)
	}
	page, err := dataaccess.Render(dataaccess.Page{Title: "Read movement events (kafka)", Status: "stable",
		Description: "Structured data-access contract that describes how to read current movement events and stores no rows",
		GeneratedBy: "curator:model",
		GeneratedAt: "2026-11-30T09:00:00Z",
		Sources:     []dataaccess.PageSource{{ID: "descriptor-src", Resource: resource, Title: "movement.yaml"}},
		Contract:    contract,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return map[string]any{
		"decision": "update", "base_sha": f.baseSHA, "base_tree_digest": publish.TreeDigest(f.files),
		"operations": []any{map[string]any{"op": "create", "path": dataaccess.PagePath(contract), "new_content": mutate(page), "claim_ids": []string{"c1"}}},
		"claims": []any{map[string]any{"id": "c1", "subject": "data-access/movement-events", "predicate": "is-declared-by", "value": "movement-events", "scope": "workspace",
			"evidence_spans": []any{map[string]any{"snapshot_id": ev.ID, "digest": ev.Digest, "quote": block}}}},
		"rationale": "The owner's descriptor declares the contract.", "uncertainty": "none", "risk": "low",
	}
}

// 32-C and 32-F: a model proposes a new data-access page. When every value is in
// the owner's descriptor it is accepted by the curator's validators, opened as a
// pull request, and published only after a human merge and the full candidate
// gate. Retrieval then returns the structured contract. The base release does
// not change until the merge.
func Test32FModelProposedContractNeedsGatesAndAHumanMerge(t *testing.T) {
	model := &scriptedModel{}
	ev := descriptorEvidence()
	f := newAgenticFixtureWith(t, model, curator.Budget{}, nil, []curator.Evidence{ev})
	model.replies = []string{agenticReply("propose_patch", f.contractDraft(ev, func(p string) string { return p }))}
	ctx := context.Background()
	actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
	if err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if err = f.activities.OpenInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
	pr, err := f.forge.PullRequest(ctx, 1)
	if err != nil || pr.State != "open" {
		t.Fatalf("PR %+v %v", pr, err)
	}
	const path = "data-access/banking/movement-events.md"
	branch, err := f.forge.BranchFiles(ctx, pr.Branch)
	if err != nil || !strings.Contains(branch[path], "kafka.consume") {
		t.Fatalf("branch content: %v", err)
	}
	uri := "kb://banking/data-access/banking/movement-events"
	if _, err := f.release.Index.Get(ctx, f.ws, uri, ""); err == nil {
		t.Fatal("an open pull request is readable as published knowledge")
	}
	if main, err := f.forge.Tree(ctx, f.baseSHA); err != nil || main[path] != "" {
		t.Fatalf("base tree changed before the merge: %v", err)
	}
	if _, err = f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "completed" {
		t.Fatalf("review %+v %v", review, err)
	}
	if _, err = f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	item, err := f.release.Index.Get(ctx, f.ws, uri, "")
	if err != nil || item.DataAccess == nil || item.DataAccess.ID != "movement-events" || item.DataAccess.Access.Tool != "kafka.consume" ||
		item.DataAccess.Classification != "workspace-shareable" {
		t.Fatalf("published item = %+v %v", item, err)
	}
	if len(item.Sources) != 1 || !strings.Contains(item.Sources[0], contractRevision) {
		t.Fatalf("provenance = %v", item.Sources)
	}
	hits, err := f.release.Index.Search(ctx, f.ws, "movement-lifecycle-v1 kafka banking", "data-access", 10)
	if err != nil || len(hits) < 2 {
		t.Fatalf("typed search = %+v %v", hits, err)
	}
}

// 32-C: a model proposal that invents the tool, the policy reference or a
// parameter fails the evidence gate. No pull request is opened.
func Test32CModelInventedContractFieldsOpenNoPullRequest(t *testing.T) {
	cases := map[string]func(string) string{
		"invented auth ref": func(p string) string {
			return strings.Replace(p, "banking-events-read-policy", "banking-admin-policy", 1)
		},
		"invented permission": func(p string) string {
			return strings.Replace(p, "- topic-read", "- topic-read\n      - topic-list", 1)
		},
		"invented parameter": func(p string) string {
			return strings.Replace(p, "        event_id:\n          type: string\n", "        event_id:\n          type: string\n        account_id:\n          type: string\n", 1)
		},
		"invented topic": func(p string) string {
			return strings.Replace(p, "resource_id: movement-lifecycle-v1", "resource_id: payments-ledger-v9", 1)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			model := &scriptedModel{}
			ev := descriptorEvidence()
			f := newAgenticFixtureWith(t, model, curator.Budget{}, nil, []curator.Evidence{ev})
			draft := f.contractDraft(ev, mutate)
			if draft["operations"].([]any)[0].(map[string]any)["new_content"] == nil {
				t.Fatal("no page")
			}
			model.replies = []string{agenticReply("propose_patch", draft)}
			ctx := context.Background()
			actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
			if err != nil || actionable {
				t.Fatalf("prepare = %v %v", actionable, err)
			}
			if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND decision='insufficient-evidence' AND abstain_reason='validation-failed'`, f.ws); n != 1 {
				t.Fatalf("decision rows = %d", n)
			}
			if n := f.count(`SELECT count(*) FROM curator_actions WHERE workspace_id=$1 AND outcome='rejected' AND reason LIKE 'data-access-%'`, f.ws); n == 0 {
				t.Fatal("the contract was not refused by the data-access gate")
			}
			if _, err := f.forge.PullRequest(ctx, 1); err == nil {
				t.Fatal("a pull request exists for an ungrounded contract")
			}
		})
	}
}

func yamlDecode(text string, out any) error { return yaml.Unmarshal([]byte(text), out) }

// withAssigned adds the fields the server assigns, as the curator does.
func withAssigned(raw map[string]any) map[string]any {
	raw["schema_version"] = 1
	raw["scope"] = "workspace"
	raw["classification"] = "workspace-shareable"
	raw["sources"] = []any{"descriptor-src"}
	raw["last_reviewed"] = "2026-11-30"
	raw["review_due"] = "2036-11-30"
	return raw
}

// 32-A, 32-F: with no model, a data-access gap and an owner's descriptor in a
// registered source, the deterministic synthesizer proposes the page at its own
// path. The proposal carries verified spans, is re-checked by publication from
// the persisted claims, needs a human merge, and is then served as a typed
// contract.
func Test32FDeterministicDescriptorFlowThroughTheAttemptPath(t *testing.T) {
	ev := descriptorEvidence()
	ev.SourceID = "distributed-systems"
	f := newAgenticFixtureWith(t, nil, curator.Budget{}, nil, []curator.Evidence{ev})
	ctx := context.Background()
	// The descriptor comes from a registered, shareable source of this workspace.
	store := sources.Store{DB: f.app, Workspace: f.ws}
	if _, err := store.Reconcile(ctx, []config.Source{{ID: "distributed-systems", Provider: "github", Owner: "dipjyotimetia", Repo: "distributed-systems",
		PinSHA: contractRevision, AllowPaths: []string{"contracts/"}, Paths: []string{contractDescriptorPath}, WorkspaceShareable: true,
		Classification: map[string]string{"contracts/": "contract"}}}); err != nil {
		t.Fatal(err)
	}
	if err := f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return sources.SetAllowTx(ctx, tx, f.ws, "distributed-systems", "provider", "ok", time.Now().UTC(), time.Now().UTC().Add(time.Hour))
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE gap_reports SET category='bad-data-access', summary='Agents cannot find how to read movement-events',
			observed='An agent copied rows because no access contract for movement-events exists', expected='A contract names the tool and permission' WHERE id=$1`, f.gap.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A configured extractor that matches nothing here turns the synthesizer on
	// without changing any other page.
	f.activities.Steps.Rules = []curator.Rule{{ID: "unrelated", EvidencePattern: "zz-never-([a-z]+)", KnowledgePattern: "zz-never-([a-z]+)"}}

	actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
	if err != nil || !actionable {
		t.Fatalf("prepare = %v %v\n%s", actionable, err, f.jsonOf("curator_decisions"))
	}
	if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND method='extractor' AND decision='update'`, f.ws); n != 1 {
		t.Fatalf("decision rows = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM curator_actions WHERE workspace_id=$1 AND kind='model'`, f.ws); n != 0 {
		t.Fatalf("the deterministic path called a model: %d", n)
	}
	if err = f.activities.OpenInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
	const path = "data-access/banking/movement-events.md"
	pr, err := f.forge.PullRequest(ctx, 1)
	if err != nil || pr.State != "open" {
		t.Fatalf("PR %+v %v", pr, err)
	}
	branch, err := f.forge.BranchFiles(ctx, pr.Branch)
	if err != nil || !strings.Contains(branch[path], "tool: kafka.consume") || strings.Contains(branch[path], "events/data-access.md") {
		var names []string
		for n := range branch {
			if strings.Contains(n, "data") {
				names = append(names, n)
			}
		}
		t.Fatalf("branch content: %v %v", err, names)
	}
	if _, ok := branch["events/data-access.md"]; ok {
		t.Fatal("the legacy fixed path was written")
	}
	if _, err = f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	if review, err := f.activities.CheckInvestigationReview(ctx, f.in, false); err != nil || review.State != "completed" {
		t.Fatalf("review %+v %v", review, err)
	}
	if _, err = f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	item, err := f.release.Index.Get(ctx, f.ws, "kb://banking/"+strings.TrimSuffix(path, ".md"), "")
	if err != nil || item.DataAccess == nil || item.DataAccess.Access.AuthRef != "banking-events-read-policy" || item.DataAccess.SourceRef.ConnectionID != "distributed-systems" {
		t.Fatalf("published item = %+v %v", item, err)
	}
}
