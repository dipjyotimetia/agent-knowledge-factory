package demo_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/traces"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.temporal.io/sdk/temporal"
)

const (
	tracePII          = "kf28-fixture@example.test"
	traceSecret       = "synthetic-trace-authorization-28"
	gapObservedCanary = "OBSERVED-CANARY-kf28-4471"
	readmeID          = "github://dipjyotimetia/distributed-systems/contracts/avro/README.md@8e6680d683ac728f0f089bd60e4a96576ab4ed45"
)

// scriptedModel is a deterministic provider for the integration tests.
type scriptedModel struct {
	mu      sync.Mutex
	replies []string
	calls   int
	prompts []string
}

func (m *scriptedModel) Name() string { return "scripted-model" }

func (m *scriptedModel) Complete(_ context.Context, req curator.CompletionRequest) (curator.CompletionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.calls
	m.calls++
	m.prompts = append(m.prompts, req.System+req.User)
	if len(m.replies) == 0 {
		return curator.CompletionResponse{}, errors.New("no scripted reply")
	}
	text := m.replies[min(i, len(m.replies)-1)]
	return curator.CompletionResponse{Text: text, InputTokens: 300, OutputTokens: 100}, nil
}

func (m *scriptedModel) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func (m *scriptedModel) allPrompts() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.prompts, "\n")
}

// failOnce wraps a ledger and fails the settlement of one model call exactly
// once. That is the point where a worker can die after the provider answered
// and before the answer is recorded.
type failOnce struct {
	curator.Ledger
	key  string
	once sync.Once
}

func (f *failOnce) Settle(ctx context.Context, ic curator.InvestigationContext, s curator.Settlement) (curator.BudgetState, error) {
	if s.Key == f.key {
		var crash bool
		f.once.Do(func() { crash = true })
		if crash {
			return curator.BudgetState{}, errors.New("simulated worker crash after the provider answered")
		}
	}
	return f.Ledger.Settle(ctx, ic, s)
}

func agenticReply(name string, args any) string {
	raw, err := json.Marshal(map[string]any{"action": name, "args": args})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// recordingForge keeps the last pull-request request so a test can inspect
// the title and body the curator sent.
type recordingForge struct {
	*publish.Memory
	mu   sync.Mutex
	last publish.Request
}

func (f *recordingForge) CreatePullRequest(ctx context.Context, r publish.Request) (publish.Result, error) {
	f.mu.Lock()
	f.last = r
	f.mu.Unlock()
	return f.Memory.CreatePullRequest(ctx, r)
}

type agenticFixture struct {
	t          *testing.T
	ws         string
	admin, app *postgres.DB
	forge      *recordingForge
	release    *publication.Service
	store      investigation.Store
	gapStore   *gaps.Service
	gap        domain.Gap
	activities *workflows.InvestigationActivities
	in         investigation.Input
	evidence   []curator.Evidence
	files      map[string]string
	baseSHA    string
}

// proposeDraft is the grounded fix for the banking dedupe gap, written as a
// model would: one hunk, one claim, one exact quote.
func (f *agenticFixture) proposeDraft() map[string]any {
	readme := f.evidence[0]
	doc := f.files["events/movement-lifecycle.md"]
	const oldSent = "External consumers must deduplicate by `movementId`."
	const newSent = "External consumers must deduplicate by `eventId`."
	if !strings.Contains(doc, oldSent) {
		f.t.Fatal("fixture drifted: the stale sentence is gone")
	}
	return map[string]any{
		"decision": "update", "base_sha": f.baseSHA, "base_tree_digest": publish.TreeDigest(f.files),
		"operations": []any{map[string]any{"op": "replace", "path": "events/movement-lifecycle.md", "old_digest": curator.DigestOf(doc),
			"hunks": []any{map[string]any{"old": oldSent, "new": newSent}}, "claim_ids": []string{"c1"}}},
		"claims": []any{map[string]any{"id": "c1", "subject": "movement-lifecycle-v1 consumers", "predicate": "deduplicate by", "value": "eventId", "scope": "workspace",
			"evidence_spans": []any{map[string]any{"snapshot_id": readme.ID, "digest": readme.Digest, "quote": "external consumers must deduplicate by `eventId`"}}}},
		"rationale": "The contract README names eventId.", "uncertainty": "none", "risk": "low",
		"evaluation_intent": map[string]any{"case_ids": []string{"mov-dedupe-key"}},
	}
}

func newAgenticFixture(t *testing.T, model curator.Completer, budget curator.Budget, wrap func(curator.Ledger) curator.Ledger) *agenticFixture {
	t.Helper()
	return newAgenticFixtureWith(t, model, budget, wrap, nil)
}

// newAgenticFixtureWith adds pinned evidence before the investigation is
// enqueued, so the attempt's identity covers it.
func newAgenticFixtureWith(t *testing.T, model curator.Completer, budget curator.Budget, wrap func(curator.Ledger) curator.Ledger, extra []curator.Evidence) *agenticFixture {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	f := &agenticFixture{t: t, ws: "agentic-" + uuid.NewString(), admin: admin, app: app}
	root := repoRoot(t)
	source := filepath.Join(root, "examples/banking/fixture-knowledge")
	files := map[string]string{}
	err := filepath.WalkDir(source, func(file string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name, err := filepath.Rel(source, file)
		if err == nil {
			files[name] = mustRead(t, file)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	evidence := recordedEvidence(t)
	for name, body := range files {
		if !strings.HasPrefix(name, "events/") || strings.Contains(body, "\nsources:") {
			continue
		}
		resource := "github://fixture/sources/" + name
		files[name] = strings.Replace(body, "\n---\n", "\nsources:\n  - resource: "+resource+"\n---\n", 1)
		evidence = append(evidence, curator.Evidence{ID: resource, Location: resource, Revision: strings.Repeat("a", 40),
			Digest: curator.DigestOf(body), Classification: "policy", Content: body})
	}
	evidence = append(evidence, extra...)
	for i := range evidence {
		evidence[i].Digest = curator.DigestOf(evidence[i].Content)
	}
	if evidence[0].ID != readmeID {
		evidence[0].ID = readmeID
	}
	f.evidence, f.files = evidence, files
	f.forge = &recordingForge{Memory: publish.NewMemory(strings.Repeat("f", 40), files)}
	identity, _, err := f.forge.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = admin.CreateWorkspace(ctx, postgres.Workspace{ID: f.ws, DisplayName: f.ws, KnowledgeRepo: identity.Repository}); err != nil {
		t.Fatal(err)
	}
	cases, err := evaluations.Load(filepath.Join(root, "examples/banking/tests/cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range cases {
		cases[i].Critical = cases[i].ID == "topic-name"
	}
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	casesPath := filepath.Join(t.TempDir(), "cases.json")
	if err = os.WriteFile(casesPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	f.release = &publication.Service{DB: app, Index: index.New(app), Workspace: f.ws, Forge: f.forge, Identity: identity,
		CasesPath: casesPath, PolicyDigest: "fixture-policy", Sources: func(context.Context) (publication.EvidenceSet, error) { return publication.EvidenceSet(evidence), nil }}
	if err = admin.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE workspaces SET publication_hold=false WHERE id=$1`, f.ws)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.release.RequestRelease(ctx, publication.Request{Trigger: "bootstrap"}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	f.baseSHA = strings.Repeat("f", 40)
	f.gapStore = gaps.NewService(app)
	tracePath, err := filepath.EvalSymlinks(filepath.Join(root, "examples/banking/tests/trace.json"))
	if err != nil {
		t.Fatal(err)
	}
	traceInput, err := traces.ReadLocal(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	traceInput = bytes.Replace(traceInput, []byte("Please check"), []byte("Contact "+tracePII+". Please check"), 1)
	traceInput = bytes.Replace(traceInput, []byte("The guide currently"), []byte("Authorization: Bearer "+traceSecret+". The guide currently"), 1)
	who := auth.Principal{WorkspaceID: f.ws, ActorID: "fixture", Role: auth.RoleAgent}
	traceRef, err := (traces.Store{DB: app}).Import(ctx, auth.Principal{WorkspaceID: f.ws, ActorID: "operator", Role: auth.RoleCurator}, "run-1", who.ActorID, traceInput)
	if err != nil {
		t.Fatal(err)
	}
	f.gap, err = f.gapStore.ReportAs(ctx, domain.GapReport{WorkspaceID: f.ws, AgentRunID: "run-1", TaskKind: "integration-testing",
		Category: domain.CategoryStaleInstruction, Summary: "Dedupe guide uses the wrong key",
		Observed: gapObservedCanary + " The guide identifies an incorrect key", Expected: "The event contract uses eventId",
		KnowledgeRefs: []string{"kb://banking/events/movement-lifecycle"}, ClientEventID: "primary", TraceRef: &traceRef}, "fixture", who)
	if err != nil {
		t.Fatal(err)
	}
	if err = app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO gap_retrieval_cases(workspace_id,gap_id,case_id) VALUES ($1,$2,'mov-dedupe-key')`, f.ws, f.gap.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.store = investigation.Store{DB: app, Workspace: f.ws, PolicyVersion: "test", MaxConcurrent: 1}
	if _, err = f.store.Enqueue(ctx, f.gap.ID); err != nil {
		t.Fatal(err)
	}
	starts, err := f.store.Starts(ctx)
	if err != nil || len(starts) != 1 {
		t.Fatalf("starts %v %v", starts, err)
	}
	f.in = starts[0]
	agentic := &workflows.Agentic{Provider: model, Policy: curator.ModelPolicy{Enabled: model != nil, AllowDataTransfer: true}, Budget: budget}
	if wrap != nil {
		agentic.Ledger = func(s investigation.Store) curator.Ledger { return wrap(s.CuratorLedger()) }
	}
	f.activities = &workflows.InvestigationActivities{Store: f.store, Agentic: agentic, Steps: workflows.Steps{
		Workspace: f.ws, Gaps: f.gapStore, DB: app, Publication: f.release, Publisher: f.forge, Evidence: evidence}}
	return f
}

func (f *agenticFixture) jsonOf(table string) string {
	f.t.Helper()
	var out strings.Builder
	err := f.app.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT to_jsonb(t)::text FROM "+table+" t WHERE workspace_id=$1", f.ws)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				return err
			}
			out.WriteString(s + "\n")
		}
		return rows.Err()
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return out.String()
}

func (f *agenticFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.app.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, args...).Scan(&n)
	}); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// 28-A, 28-D, 28-F, 28-G: a mock model investigates a gap, the proposal goes
// through the unchanged PR gates, a human merge publishes it, and the ledger
// holds no prompt text.
func Test28AAgenticAttemptOpensAGatedPullRequestAndPublishes(t *testing.T) {
	model := &scriptedModel{}
	f := newAgenticFixture(t, model, curator.Budget{}, nil)
	model.replies = []string{
		agenticReply("search_knowledge", map[string]any{"query": "movement lifecycle dedupe", "limit": 3}),
		agenticReply("read_evidence", map[string]any{"id": readmeID}),
		agenticReply("propose_patch", f.proposeDraft()),
	}
	ctx := context.Background()
	actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
	if err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if err = f.activities.OpenInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
	pr, err := f.forge.PullRequest(ctx, 1)
	if err != nil || pr.Branch != "curator/"+f.in.AttemptID || pr.State != "open" {
		t.Fatalf("PR %+v %v", pr, err)
	}
	branch, err := f.forge.BranchFiles(ctx, pr.Branch)
	if err != nil || !strings.Contains(branch["events/movement-lifecycle.md"], "deduplicate by `eventId`") {
		t.Fatalf("branch content: %v", err)
	}
	// The default branch and the published index are untouched until a human merges.
	if main, err := f.forge.Tree(ctx, f.baseSHA); err != nil || strings.Contains(main["events/movement-lifecycle.md"], "`eventId`") {
		t.Fatalf("base tree changed before merge: %v", err)
	}
	var body string
	if err = f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT claim_evidence_map::text FROM proposals WHERE id=$1`, f.in.AttemptID).Scan(&body)
	}); err != nil {
		t.Fatal(err)
	}
	var claims []curator.Claim
	if err = json.Unmarshal([]byte(body), &claims); err != nil || len(claims) != 1 || !curator.Structured(claims) || claims[0].Value != "eventId" {
		t.Fatalf("stored claims %s %v", body, err)
	}
	if model.callCount() != 3 {
		t.Fatalf("provider calls = %d", model.callCount())
	}
	for _, leak := range []string{"golden", tracePII, traceSecret, "Please check whether", "The guide currently points"} {
		if strings.Contains(model.allPrompts(), leak) {
			t.Fatalf("a prompt carries %q: raw trace or golden material reached the provider", leak)
		}
	}
	// Ledger proof: budget, ordered actions, decision, audit.
	if f.count(`SELECT model_calls*100+source_fetches*10+tool_steps FROM curator_budgets WHERE workspace_id=$1`, f.ws) != 3*100+1*10+3 {
		t.Fatal("budget row does not match the work done")
	}
	if n := f.count(`SELECT count(*) FROM curator_actions WHERE workspace_id=$1 AND kind='model' AND outcome='ok'`, f.ws); n != 3 {
		t.Fatalf("model actions = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND decision='update' AND method='model' AND ack_required=0`, f.ws); n != 1 {
		t.Fatalf("decision rows = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='curator-decision'`, f.ws); n != 1 {
		t.Fatalf("audit events = %d", n)
	}
	if err = f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error { return audit.Verify(ctx, tx, f.ws) }); err != nil {
		t.Fatalf("audit chain: %v", err)
	}
	// No prompt or gap text in the operational ledger, audit or PR metadata.
	for _, table := range []string{"curator_budgets", "curator_actions", "audit_events"} {
		if strings.Contains(f.jsonOf(table), gapObservedCanary) {
			t.Fatalf("%s holds gap text", table)
		}
	}
	for _, sink := range []string{f.forge.last.Title, f.forge.last.Body} {
		if strings.Contains(sink, gapObservedCanary) {
			t.Fatal("PR metadata holds gap text")
		}
	}
	if !strings.Contains(f.forge.last.Body, "quote sha256") || !strings.Contains(f.forge.last.Body, "A human must merge this") {
		t.Fatalf("PR body does not show the evidence span: %s", f.forge.last.Body)
	}
	// A human merges. Publication re-verifies the spans and promotes.
	if _, err = f.forge.HumanMerge(1); err != nil {
		t.Fatal(err)
	}
	review, err := f.activities.CheckInvestigationReview(ctx, f.in, false)
	if err != nil || review.State != "completed" {
		t.Fatalf("review %+v %v", review, err)
	}
	if _, err = f.release.Process(ctx); err != nil {
		t.Fatal(err)
	}
	current, err := f.gapStore.Status(ctx, f.ws, f.gap.ID)
	if err != nil || (current.State != domain.StatePublished && current.State != domain.StateVerified) {
		t.Fatalf("gap after merge %+v %v", current, err)
	}
}

// 28-D: a worker that dies after the provider answered resumes from the
// ledger. The interrupted call stays counted and no completed step repeats.
func Test28DAgenticAttemptResumesAfterACrash(t *testing.T) {
	model := &scriptedModel{}
	f := newAgenticFixture(t, model, curator.Budget{MaxModelCalls: 4, MaxTokens: 20000}, func(l curator.Ledger) curator.Ledger { return &failOnce{Ledger: l, key: "model:2"} })
	model.replies = []string{
		agenticReply("read_evidence", map[string]any{"id": readmeID}),
		agenticReply("propose_patch", f.proposeDraft()),
	}
	ctx := context.Background()
	if _, err := f.activities.PrepareInvestigation(ctx, f.in); err == nil {
		t.Fatal("the simulated crash did not surface")
	}
	if _, ok := lookupDecision(t, f); ok {
		t.Fatal("a decision was recorded before the crash")
	}
	actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
	if err != nil || !actionable {
		t.Fatalf("resume = %v %v", actionable, err)
	}
	if model.callCount() != 3 {
		t.Fatalf("provider calls = %d: want 1 read, 1 lost answer, 1 repeat", model.callCount())
	}
	if n := f.count(`SELECT model_calls FROM curator_budgets WHERE workspace_id=$1`, f.ws); n != 3 {
		t.Fatalf("budget counted %d calls", n)
	}
	if n := f.count(`SELECT count(*) FROM curator_actions WHERE workspace_id=$1 AND kind='model' AND outcome='ok'`, f.ws); n != 2 {
		t.Fatalf("completed model steps = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM proposals WHERE workspace_id=$1`, f.ws); n != 1 {
		t.Fatalf("proposals = %d", n)
	}
	// A third run is final: the decision is returned without another call.
	if _, err = f.activities.PrepareInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
	if model.callCount() != 3 {
		t.Fatalf("a finished attempt called the provider again: %d", model.callCount())
	}
}

func lookupDecision(t *testing.T, f *agenticFixture) (string, bool) {
	t.Helper()
	var decision string
	err := f.app.WithWorkspace(context.Background(), f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT decision FROM curator_decisions WHERE workspace_id=$1`, f.ws).Scan(&decision)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return decision, true
}

// 28-D: exhausting a budget ends the attempt visibly. Nothing is approved and
// no pull request is opened.
func Test28DAgenticBudgetExhaustionIsVisible(t *testing.T) {
	model := &scriptedModel{replies: []string{agenticReply("read_evidence", map[string]any{"id": readmeID, "length": 64})}}
	f := newAgenticFixture(t, model, curator.Budget{MaxModelCalls: 2}, nil)
	ctx := context.Background()
	actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
	if err != nil || actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if model.callCount() != 2 {
		t.Fatalf("provider calls = %d, cap is 2", model.callCount())
	}
	// A budget stop says nothing about the evidence: the gap is requeueable.
	current, err := f.gapStore.Status(ctx, f.ws, f.gap.ID)
	if err != nil || current.State != domain.StateTriaged {
		t.Fatalf("gap %+v %v", current, err)
	}
	events, err := f.gapStore.Events(ctx, f.ws, f.gap.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, e := range events {
		seen = seen || strings.Contains(e.Reason, "budget-exhausted:model-calls")
	}
	if !seen {
		t.Fatalf("the budget stop is not visible in the gap history: %+v", events)
	}
	if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND decision='insufficient-evidence' AND abstain_reason='budget-exhausted'`, f.ws); n != 1 {
		t.Fatalf("decision rows = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM proposals WHERE workspace_id=$1`, f.ws); n != 0 {
		t.Fatalf("an exhausted attempt stored %d proposals", n)
	}
	if _, err := f.forge.PullRequest(ctx, 1); err == nil {
		t.Fatal("a pull request was opened")
	}
}

// 28-E: a model that is off, or a workspace that refuses data transfer,
// leaves the gap with a visible reason and sends nothing.
func Test28EAgenticModelOffAbstains(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	actionable, err := f.activities.PrepareInvestigation(context.Background(), f.in)
	if err != nil || actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND abstain_reason='no-curator-configured'`, f.ws); n != 1 {
		t.Fatalf("decision rows = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM curator_actions WHERE workspace_id=$1 AND kind='model'`, f.ws); n != 0 {
		t.Fatalf("model actions = %d", n)
	}
}

// 28-F: the deterministic banking flow still works through the new attempt
// path with no model, from configuration alone.
func Test28FDeterministicBankingFlowThroughTheAttemptPath(t *testing.T) {
	f := newAgenticFixture(t, nil, curator.Budget{}, nil)
	f.activities.Steps.Rules = []curator.Rule{curator.BankingDedupeRule()}
	ctx := context.Background()
	actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
	if err != nil || !actionable {
		t.Fatalf("prepare = %v %v", actionable, err)
	}
	if err = f.activities.OpenInvestigation(ctx, f.in); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND method='extractor' AND decision='update'`, f.ws); n != 1 {
		t.Fatalf("decision rows = %d", n)
	}
	if n := f.count(`SELECT count(*) FROM curator_actions WHERE workspace_id=$1 AND kind='model'`, f.ws); n != 0 {
		t.Fatalf("the deterministic path called a model: %d", n)
	}
	var body string
	if err = f.app.WithWorkspace(ctx, f.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT claim_evidence_map::text FROM proposals WHERE id=$1`, f.in.AttemptID).Scan(&body)
	}); err != nil {
		t.Fatal(err)
	}
	var claims []curator.Claim
	if err = json.Unmarshal([]byte(body), &claims); err != nil || len(claims) == 0 || curator.Structured(claims) {
		t.Fatalf("extractor claims must keep the legacy shape: %s %v", body, err)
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
	current, err := f.gapStore.Status(ctx, f.ws, f.gap.ID)
	if err != nil || (current.State != domain.StatePublished && current.State != domain.StateVerified) {
		t.Fatalf("gap %+v %v", current, err)
	}
}

// 28-F: the unchanged gates still apply to a model proposal that satisfied the
// curator's own validators. A proposal whose bundle is not conformant is
// stopped before any pull request exists.
func Test28FPublicationGatesStillStopAModelProposal(t *testing.T) {
	model := &scriptedModel{}
	f := newAgenticFixture(t, model, curator.Budget{}, nil)
	readme := f.evidence[0]
	// The added sentence is a whole sentence of the contract README, so the
	// curator's grounding accepts it and only the bundle gate can stop it.
	const sentence = "`movement-lifecycle-v1` has no in-repo consumer—external consumers must deduplicate by `eventId`."
	broken := "---\ntitle: \"Broken\n---\n\n# Dedupe\n\n" + sentence + "\n"
	draft := f.proposeDraft()
	draft["operations"] = []any{map[string]any{"op": "create", "path": "events/broken.md", "new_content": broken, "claim_ids": []string{"c1"}}}
	draft["claims"].([]any)[0].(map[string]any)["evidence_spans"] = []any{map[string]any{"snapshot_id": readme.ID, "digest": readme.Digest,
		"quote": sentence}}
	model.replies = []string{agenticReply("propose_patch", draft)}
	ctx := context.Background()
	actionable, err := f.activities.PrepareInvestigation(ctx, f.in)
	if err != nil || !actionable {
		t.Fatalf("the curator's own validators should accept the draft: %v %v", actionable, err)
	}
	err = f.activities.OpenInvestigation(ctx, f.in)
	if err == nil {
		t.Fatal("a non-conformant proposal reached the forge")
	}
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || !app.NonRetryable() || app.Type() != "validation" {
		t.Fatalf("the gate must reject, not fail transiently: %v", err)
	}
	if _, err = f.forge.PullRequest(ctx, 1); err == nil {
		t.Fatal("a pull request was opened")
	}
}
