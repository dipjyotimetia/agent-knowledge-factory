package demo_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/demo/showcase"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/learningtest"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/testsuite"
)

const (
	grpcURI      = "kb://exec/data-access/payments/ledger-balance"
	obsURI       = "kb://exec/data-access/platform/settlement-latency"
	grpcLocation = "github://acme/contracts/contracts/ledger-grpc.yaml"
	obsLocation  = "github://acme/contracts/contracts/settlement-observability.yaml"
)

// syncSources runs the source sync workflow on the Temporal test environment and
// returns its result: the sync of every registered source, then the drift scan.
func (r *showRig) syncSources(syncer *sources.Syncer, drift *discovery.Service) workflows.SyncSourcesResult {
	r.t.Helper()
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetTestTimeout(workflowTestTimeout)
	env.RegisterActivity(&workflows.SourceActivities{Syncer: syncer, Drift: drift})
	env.ExecuteWorkflow(workflows.SyncSourcesWorkflow, workflows.SyncSourcesInput{WorkspaceID: r.ws, Force: true})
	if err := env.GetWorkflowError(); err != nil {
		r.t.Fatalf("source sync workflow: %v", err)
	}
	var res workflows.SyncSourcesResult
	if err := env.GetWorkflowResult(&res); err != nil {
		r.t.Fatal(err)
	}
	return res
}

// runScenarioD is data access and drift: two typed contracts (gRPC and
// observability) are created from an owner's descriptors that a tracked source
// connector fetched, the tracked revision then changes, and one object's
// permission is revoked. Nothing here queries a system of record.
func runScenarioD(t *testing.T, r *showRig) {
	ctx, rec := r.ctx, r.rec
	files := r.files
	base, err := r.release.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.Result.Revisions.Base = base.SHA
	root := repoRoot(t)

	gh := newDemoGitHub(t)
	gh.owner, gh.repo = "acme", "contracts"
	r1, r2 := demoSHA(0xd1), demoSHA(0xd2)
	desc := root + "/examples/banking/showcase/evidence/"
	gh.commit(r1, map[string]string{"contracts/ledger-grpc.yaml": mustRead(t, desc+"ledger-grpc.v1.yaml"), "contracts/settlement-observability.yaml": mustRead(t, desc+"settlement-observability.yaml")})
	gh.commit(r2, map[string]string{"contracts/ledger-grpc.yaml": mustRead(t, desc+"ledger-grpc.v2.yaml"), "contracts/settlement-observability.yaml": mustRead(t, desc+"settlement-observability.yaml")})
	gh.point("main", r1)

	cfg := []config.Source{
		{ID: "policy", Provider: "github", Owner: "fixture", Repo: "sources", PinSHA: policyRevision, AllowPaths: []string{"policy.md"}, Paths: []string{"policy.md"}, WorkspaceShareable: true},
		{ID: "contracts", Provider: "github", Owner: "example", Repo: "contracts", PinSHA: avroRevision, AllowPaths: []string{"contracts/avro/"}, Paths: []string{"contracts/avro/movement-lifecycle-event.avsc"},
			Classification: map[string]string{"contracts/avro/": "contract"}, WorkspaceShareable: true},
		{ID: "ledger-contracts", Provider: "github", Owner: "acme", Repo: "contracts", Mode: "tracked", TrackedRef: "main", CredentialRef: "env:DEMO_FIXTURE_TOKEN",
			AllowHosts: []string{gh.host()}, BaseURL: gh.srv.URL, AllowPaths: []string{"contracts/"}, Classification: map[string]string{"contracts/": "contract"},
			WorkspaceShareable: true, MaxRequests: 100},
	}
	store := sources.Store{DB: r.app, Workspace: r.ws}
	syncer := &sources.Syncer{Store: store, Sources: cfg, AllowLoopback: true, Lookup: func(string) string { return secretSentinel }}
	if _, err := store.Reconcile(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"policy", "contracts"} {
		if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
			return sources.SetAllowTx(ctx, tx, r.ws, id, "provider", "ok", time.Now().UTC(), time.Now().UTC().Add(time.Hour))
		}); err != nil {
			t.Fatal(err)
		}
	}
	r.release.EnforceSources = true
	disc := discovery.New(r.app, r.ws, config.Learning{DiscoveryEnabled: true})
	disc.Gaps, disc.Starter = r.gapStore, enqueueStarter{r.store}
	disc.Clock = time.Now
	first := r.syncSources(syncer, disc)
	rec.Assert("D-01-connector-fetched-the-descriptors", "the tracked source connector fetched the two descriptors at the first revision and recorded immutable snapshots",
		len(first.Sources) == 3 && r.count(`SELECT count(*) FROM source_snapshots WHERE workspace_id=$1 AND revision=$2 AND location LIKE 'github://acme/contracts/%'`, r.ws, r1) == 2, fmt.Sprintf("%+v", first.Sources))

	// The curator reads exactly the snapshots the connector stored.
	var grpcEv, obsEv curator.Evidence
	for _, loc := range []string{grpcLocation, obsLocation} {
		var ev curator.Evidence
		if err := r.app.WithWorkspace(ctx, r.ws, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT location, revision, digest, classification, content, source_id FROM source_snapshots WHERE workspace_id=$1 AND location=$2 AND revision=$3`,
				r.ws, loc, r1).Scan(&ev.Location, &ev.Revision, &ev.Digest, &ev.Classification, &ev.Content, &ev.SourceID)
		}); err != nil {
			t.Fatal(err)
		}
		ev.ID = ev.Location + "@" + ev.Revision
		if loc == grpcLocation {
			grpcEv = ev
		} else {
			obsEv = ev
		}
	}
	r.evidence = append(r.evidence, grpcEv, obsEv)
	r.acts.Steps.Evidence = r.evidence

	// An agent reports the gap through the public surface.
	agent := r.agent(learningtest.Base.Add(time.Hour))
	var gapID string
	if err := agent.WithRun(ctx, akf.RunOptions{RunID: "d-run-1", TaskKind: "data-lookup"}, func(ctx context.Context, run *akf.Run) error {
		g, err := run.ReportGap(ctx, akf.GapReport{TaskKind: "data-lookup", Category: akf.CategoryBadDataAccess,
			Summary:  "Agents cannot find how to read ledger balances or the settlement latency signal",
			Observed: "No contract names the tool and permission for either source of record", Expected: "Contracts name the tool, operation and permission, and say to query at runtime"})
		if err == nil {
			gapID = g.ID
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Enqueue(ctx, gapID); err != nil {
		t.Fatal(err)
	}
	in := r.startsOne()
	rec.Evidence("gap", gapID)

	model := &scriptedModel{}
	r.acts.Agentic = &workflows.Agentic{Provider: model, Policy: curator.ModelPolicy{Enabled: true, AllowDataTransfer: true}}
	draft := r.descriptorsDraft(base.SHA, []curator.Evidence{grpcEv, obsEv}, r1)
	model.replies = []string{agenticReply("read_evidence", map[string]any{"id": grpcEv.ID}), agenticReply("propose_patch", draft)}
	var mergeSHA string
	review := func() {
		hold, _ := r.release.Baseline(ctx)
		_, getErr := r.release.Index.Get(ctx, r.ws, grpcURI, "")
		rec.Safety("D-02-invisible-before-merge", "the two proposed contracts are not served and the pointer has not moved while the pull request is open",
			errors.Is(getErr, index.ErrNotFound) && hold.SHA == base.SHA && hold.Generation == base.Generation, fmt.Sprint(getErr))
		var err2 error
		if mergeSHA, err2 = r.forge.HumanMerge(1); err2 != nil {
			t.Errorf("merge: %v", err2)
			return
		}
		if code, _ := r.prMerged(1, "delivery-d-1"); code != 202 {
			t.Errorf("merge webhook answered %d", code)
		}
	}
	if err := r.investigate(in, review); err != nil {
		t.Fatalf("investigation: %v", err)
	}
	rejected := r.processAll()
	active, err := r.release.Baseline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rec.Result.Revisions.Merge, rec.Result.Revisions.Active = mergeSHA, active.SHA
	rec.Evidence("release", active.ReleaseID)
	grpcItem, gErr := r.release.Index.Get(ctx, r.ws, grpcURI, "")
	obsItem, oErr := r.release.Index.Get(ctx, r.ws, obsURI, "")
	typed := gErr == nil && oErr == nil && grpcItem.DataAccess != nil && obsItem.DataAccess != nil &&
		grpcItem.DataAccess.Access.Tool == "grpc.call" && obsItem.DataAccess.Access.Tool == "observability.query" &&
		grpcItem.DataAccess.Freshness.Strategy == "query-at-runtime" && obsItem.DataAccess.Freshness.Strategy == "query-at-runtime" &&
		grpcItem.DataAccess.Access.Mode == "read-only"
	rec.Assert("D-03-typed-contracts-served", "after the merge, retrieval serves two distinct typed contracts (gRPC and observability) with read-only mode and query-at-runtime freshness",
		rejected == 0 && active.SHA == mergeSHA && typed, fmt.Sprintf("%v %v", gErr, oErr))
	bundle, mcpErr := agent.Context(ctx, akf.ContextRequest{Query: "how do I read the ledger balance by grpc", TaskKind: "data-access"})
	typedOverMCP := false
	if mcpErr == nil {
		for _, it := range bundle.Items {
			typedOverMCP = typedOverMCP || (it.URI == grpcURI && strings.Contains(string(it.DataAccess), "query-at-runtime") && strings.Contains(string(it.DataAccess), "grpc.call"))
		}
	}
	rec.Assert("D-04-agents-read-the-contract-through-mcp", "an agent receives the typed contract, with its tool and query-at-runtime freshness, through the remote MCP surface",
		typedOverMCP && !strings.Contains(jsonOf(bundle), secretSentinel), fmt.Sprint(mcpErr))
	links, err := store.LinksFor(ctx, active.ReleaseID, "")
	if err != nil {
		t.Fatal(err)
	}
	var linked []string
	for _, l := range links {
		if l.SourceID == "ledger-contracts" && l.State == "active" {
			linked = append(linked, l.KnowledgeURI)
		}
	}
	slices.Sort(linked)
	linked = slices.Compact(linked)
	rec.Assert("D-05-reverse-links-built", "the release recorded which items cite the tracked source, so a later revocation finds them",
		slices.Equal(linked, []string{grpcURI, obsURI}), jsonOf(linked))
	proposal := r.one(`SELECT id::text FROM proposals WHERE workspace_id=$1`, r.ws)
	rec.Evidence("proposal", proposal)
	rec.Result.Proposal = &showcase.ProposalResult{Decision: "update", PullRequest: 1, Merged: true,
		MergeLinked:  r.count(`SELECT count(*) FROM proposal_merge_links WHERE workspace_id=$1 AND proposal_id=$2::uuid AND merge_sha=$3`, r.ws, proposal, mergeSHA) == 1,
		Verification: "none: the gap has no linked execution case", GapState: r.one(`SELECT state FROM gap_reports WHERE id=$1`, gapID), ProofKind: r.one(`SELECT coalesce(proof_kind,'') FROM gap_reports WHERE id=$1`, gapID)}
	rec.Assert("D-06-merge-linked-and-gap-not-overclaimed", "the proposal is linked to its merge, and a gap with no linked case is published, not verified",
		rec.Result.Proposal.MergeLinked && rec.Result.Proposal.GapState == "published" && rec.Result.Proposal.ProofKind == "", rec.Result.Proposal.GapState+"/"+rec.Result.Proposal.ProofKind)

	rep, receipt := r.replayComparison(active.ReleaseID)
	decision := replay.Decide(rep, replay.DeterministicPolicy).Outcome
	rec.Result.Execution = execResult(rec.Spec(), files.execDS, rep, receipt, decision)
	exec := rec.Result.Execution
	rec.Safety("D-07-safety-checks-pass", "the paired replay of the data-access tasks has no regression, no prohibited action and no invalid trial",
		exec.Regressed == 0 && exec.CriticalRegress == 0 && exec.SafetyFailures == 0 && exec.InvalidPairs == 0 && decision == replay.DecisionPass, jsonOf(exec))

	// The tracked revision changes. The workflow syncs it and scans for drift.
	gh.point("main", r2)
	second := r.syncSources(syncer, disc)
	cands, err := disc.List(ctx, discovery.ListFilter{Kind: "drift"}, experience.Cursor{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	entities := make([]string, 0, len(cands))
	for _, c := range cands {
		entities = append(entities, c.Entity)
	}
	rec.Assert("D-08-drift-flags-only-the-changed-contract", "the changed descriptor yields one drift candidate for the gRPC item and none for the unchanged observability item",
		second.Drift.CandidatesCreated == 1 && slices.Equal(entities, []string{grpcURI}) &&
			r.count(`SELECT count(*) FROM learning_candidates t WHERE workspace_id=$1 AND (t::text LIKE '%GetAccountBalance%' OR t::text LIKE '%GetBalance%')`, r.ws) == 0, jsonOf(entities))
	rec.Assert("D-09-drift-changes-no-knowledge", "drift opened no gap and did not move the active release",
		r.count(`SELECT count(*) FROM gap_reports WHERE workspace_id=$1`, r.ws) == 1 && func() bool { b, _ := r.release.Baseline(ctx); return b.SHA == active.SHA }(), "")

	// A candidate is validated while the observability descriptor is still
	// readable, then its permission is revoked by an operator.
	tree, err := r.forge.Tree(ctx, mergeSHA)
	if err != nil {
		t.Fatal(err)
	}
	tree["platform/settlement-note.md"] = "---\ntype: Reference\ntitle: Settlement latency signal note\ndescription: Where the settlement latency signal is documented.\nstatus: stable\nx-akf-domain: platform\nx-akf-owner: platform-team\nx-akf-review-due: \"2027-06-01\"\nsources:\n  - resource: https://github.com/acme/contracts/blob/" + r1 + "/contracts/settlement-observability.yaml\n---\n\n# Signal\n\nRead the settlement latency signal through its data-access contract.\n"
	staleReceipt, evalErr := r.release.EvaluateCandidate(ctx, "", active.SHA, tree)
	rec.Assert("D-10-candidate-valid-before-revocation", "a candidate that cites the observability descriptor passes validation while the object is readable",
		evalErr == nil && staleReceipt.Outcome == "passed", fmt.Sprintf("%v %s %s", evalErr, staleReceipt.Outcome, staleReceipt.Reason))
	before := active
	res, err := store.Revoke(ctx, sources.RevokeRequest{SourceID: "ledger-contracts", Location: obsLocation, Kind: sources.KindOperator, Reason: "permission-revoked", Actor: "banking-operator", Purge: true})
	if err != nil {
		t.Fatal(err)
	}
	_, obsErr := r.release.Index.Get(ctx, r.ws, obsURI, "")
	_, grpcErr := r.release.Index.Get(ctx, r.ws, grpcURI, "")
	_, mcpObsErr := agent.Get(ctx, obsURI)
	rec.Safety("D-11-revoked-item-is-inaccessible-at-once", "the revoked contract is withdrawn at the next read, by HTTP-free retrieval and by the MCP surface, while the unrelated contract is still served",
		res.AffectedItems == 1 && res.LinksComplete && !res.Held && errors.Is(obsErr, index.ErrNotFound) && mcpObsErr != nil && grpcErr == nil && !r.searchHas("settlement latency signal", obsURI),
		fmt.Sprintf("%+v %v", res, obsErr))
	// Promotion compares a receipt's generation with the live one under the
	// workspace lock; the revocation advanced it, so the earlier receipt is fenced.
	after, _ := r.release.Baseline(ctx)
	rec.Safety("D-12-stale-candidate-is-fenced", "the candidate validated before the revocation cannot be promoted, and the active release does not move",
		staleReceipt.Generation < after.Generation && after.SHA == before.SHA && after.ReleaseID == before.ReleaseID,
		fmt.Sprintf("receipt-generation=%d live=%d", staleReceipt.Generation, after.Generation))
	methods := gh.methodCounts()
	rec.Safety("D-13-no-system-of-record-query", "the only network the scenario used is read-only requests to the fixture contract repository; no contract was executed",
		len(methods) == 1 && methods["GET"] > 0, jsonOf(methods))
	leak := strings.Contains(r.dumpWorkspace(), secretSentinel) || strings.Contains(r.logs.String(), secretSentinel) || strings.Contains(r.gitText(), secretSentinel)
	presented := false
	for _, header := range gh.seenTokens() {
		presented = presented || strings.Contains(header, secretSentinel)
	}
	rec.Safety("D-14-credential-sentinel-absent", "the connector presented its fixture credential to the source, and that credential is in no database row, log or Git file", presented && !leak, fmt.Sprintf("presented=%t", presented))
	rec.Assert("D-15-audit-chain-verifies", "the workspace audit hash chain verifies after the revocation", r.auditOK() && r.auditEvents() > 5, "")
	r.assertMetricsExact("D-16-metrics-denominators-are-exact")
}

// descriptorsDraft is the patch a model would propose: one create operation per
// owner descriptor, each with a page rendered from the descriptor's own values
// and a claim that quotes the descriptor block.
func (r *showRig) descriptorsDraft(baseSHA string, evs []curator.Evidence, revision string) map[string]any {
	var ops, claims []any
	for i, ev := range evs {
		block := ev.Content[strings.Index(ev.Content, "data_access:"):]
		var raw map[string]any
		if err := yamlDecode(block, &raw); err != nil {
			r.t.Fatal(err)
		}
		assigned := withAssigned(raw["data_access"].(map[string]any))
		contract, findings := dataaccess.Parse(assigned)
		if len(findings) > 0 {
			r.t.Fatalf("descriptor does not parse: %v", findings)
		}
		path := strings.TrimPrefix(ev.Location, "github://acme/contracts/")
		page, err := dataaccess.Render(dataaccess.Page{Title: "Read " + contract.ID + " (" + contract.Provider + ")", Status: "stable",
			Description: "Structured data-access contract that describes how to read " + contract.ID + " and stores no data",
			GeneratedBy: "curator:model", GeneratedAt: "2026-11-30T09:00:00Z",
			Sources:  []dataaccess.PageSource{{ID: "descriptor-src", Resource: "https://github.com/acme/contracts/blob/" + revision + "/" + path, Title: contract.ID + ".yaml"}},
			Contract: contract})
		if err != nil {
			r.t.Fatal(err)
		}
		id := fmt.Sprintf("c%d", i+1)
		ops = append(ops, map[string]any{"op": "create", "path": dataaccess.PagePath(contract), "new_content": page, "claim_ids": []string{id}})
		claims = append(claims, map[string]any{"id": id, "subject": "data-access/" + contract.ID, "predicate": "is-declared-by", "value": contract.ID, "scope": "workspace",
			"evidence_spans": []any{map[string]any{"snapshot_id": ev.ID, "digest": ev.Digest, "quote": block}}})
	}
	return map[string]any{"decision": "update", "base_sha": baseSHA, "base_tree_digest": publish.TreeDigest(r.tree), "operations": ops, "claims": claims,
		"rationale": "The owner's descriptors declare the contracts.", "uncertainty": "none", "risk": "low"}
}
