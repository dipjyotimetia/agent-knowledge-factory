package workflows

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// mergeRecorder is a forge that records what the curator asks the narrow
// auto-merge path to consider, and merges nothing.
type mergeRecorder struct {
	*publish.Memory
	got []publish.AutoMergeRequest
}

func (m *mergeRecorder) RequestNonSkillAutoMerge(_ context.Context, req publish.AutoMergeRequest) (publish.AutoMergeResult, error) {
	m.got = append(m.got, req)
	return publish.AutoMergeResult{Action: "refused", Reason: "recorded", Number: req.Number}, nil
}

// The stored retry of the non-skill auto-merge gate pins the head the pull
// request had when it was evaluated and opened, never the live head, and it
// reads the real source revisions.
func TestStoredAutoMergePinsTheEvaluatedHeadAndStoredSources(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := "automerge-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("a", 40)
	pinned := `[{"location":"github://fixture/sources/policy.md","revision":"` + sha + `","digest":"sha256:abc"}]`
	unpinned := `[{"location":"github://fixture/sources/policy.md","revision":"` + sha + `","digest":""}]`
	insert := func(head string, number int, sources string) string {
		t.Helper()
		id := uuid.NewString()
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,head_sha,git_pr_number,source_revisions)
				VALUES($1,$2,ARRAY[$3]::uuid[],'low','open','update',$4,$5,$6::jsonb)`, id, ws, uuid.NewString(), head, number, sources)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	forge := &mergeRecorder{Memory: publish.NewMemory("base", map[string]string{"guide.md": "text\n"})}
	steps := &Steps{Workspace: ws, DB: app, Publisher: forge, Publication: &publication.Service{},
		AutoMerge: publish.AutoMergePolicy{Enabled: true}}

	steps.considerStoredAutoMerge(ctx, insert("evaluated-head", 1, pinned), 1)
	if len(forge.got) != 1 || forge.got[0].HeadSHA != "evaluated-head" || !forge.got[0].EvidencePinned || forge.got[0].Number != 1 {
		t.Fatalf("stored retry asked %+v, want the evaluated head and pinned evidence", forge.got)
	}
	steps.considerStoredAutoMerge(ctx, insert("evaluated-head", 2, unpinned), 2)
	if len(forge.got) != 2 || forge.got[1].EvidencePinned {
		t.Fatalf("a source without a digest counted as pinned: %+v", forge.got)
	}
	// No recorded head reaches the forge with an empty head, which the forge
	// refuses as head-unpinned (disarming an armed pull request). A pull
	// request other than the recorded one is refused before the forge is asked.
	// A parked review re-checks with the stored head too, so a push after
	// the evaluation disarms an armed pull request, but asks never to arm.
	steps.considerParkedAutoMerge(ctx, insert("evaluated-head", 30, pinned), 30)
	if len(forge.got) != 3 || !forge.got[2].NoArm || forge.got[2].HeadSHA != "evaluated-head" || forge.got[1].NoArm {
		t.Fatalf("parked re-check asked %+v, want the evaluated head and no arming", forge.got)
	}
	forge.got = forge.got[:2]
	steps.considerStoredAutoMerge(ctx, insert("", 3, pinned), 3)
	if len(forge.got) != 3 || forge.got[2].HeadSHA != "" {
		t.Fatalf("an unrecorded head was not sent unpinned: %+v", forge.got)
	}
	steps.considerStoredAutoMerge(ctx, insert("evaluated-head", 4, pinned), 5)
	if len(forge.got) != 3 {
		t.Fatalf("another pull request reached the forge: %+v", forge.got)
	}
	// With the opt-in off, a proposal that never armed auto-merge does not
	// reach the forge at all.
	steps.AutoMerge.Enabled = false
	steps.considerStoredAutoMerge(ctx, insert("evaluated-head", 6, pinned), 6)
	if len(forge.got) != 3 {
		t.Fatalf("an unarmed proposal reached the forge with the opt-in off: %+v", forge.got)
	}
	// No stored passing evaluation: the gate is told so, whatever the
	// service configuration.
	for i, req := range forge.got {
		if req.EvalPassed {
			t.Fatalf("request %d claimed an evaluation that was never stored", i)
		}
	}
	// A passing receipt for the proposal, recorded on its attempt, is what
	// makes the stored retry evaluated.
	steps.AutoMerge.Enabled = true
	evaluated := insert("evaluated-head", 7, pinned)
	reported, err := gaps.NewService(app).Report(ctx, domain.GapReport{WorkspaceID: ws, AgentRunID: "run", TaskKind: "test",
		Category: domain.CategoryMissingProcedure, Summary: "Need a procedure", Observed: "Missing", Expected: "Procedure",
		ClientEventID: "evaluated"}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	gap, base := reported.ID, uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE proposals SET gap_ids=ARRAY[$3]::uuid[] WHERE workspace_id=$1 AND id=$2`, ws, evaluated, gap); err != nil {
			return err
		}
		for _, row := range []struct{ id, proposal, outcome string }{{base, "", "passed"}, {evaluated, evaluated, "passed"}} {
			if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,proposal_id,lease_token,baseline_sha,generation,git_sha,
				tree_digest,policy_digest,dataset_digest,evaluator_digest,outcome,reason,results)
				VALUES($1,$2,NULLIF($3,'')::uuid,0,'',0,'base','tree','policy','dataset','evaluator',$4,'fixture','[]')`, ws, row.id, row.proposal, row.outcome); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
			VALUES($1,$2,'fixture/knowledge','base','tree','policy','dataset',$2)`, ws, base); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO investigation_attempts(workspace_id,id,gap_id,base_release_id,policy_version,state,proposal_id,evaluation_receipt_id)
			VALUES($1,$2,$3,$4,'v1','review',$2,$2)`, ws, evaluated, gap, base)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	steps.considerStoredAutoMerge(ctx, evaluated, 7)
	if last := forge.got[len(forge.got)-1]; last.Number != 7 || !last.EvalPassed {
		t.Fatalf("a stored passing evaluation was not forwarded: %+v", last)
	}
	var refused int
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='non-skill-auto-merge-refused' AND details->>'reason'='stale-head'`, ws).Scan(&refused)
	}); err != nil {
		t.Fatal(err)
	}
	if refused != 1 {
		t.Fatalf("stale-head refusals audited = %d", refused)
	}
}

// Auto-merge reads the persisted withdrawals and open quarantines, and the
// stored retry forwards the proposal's risk and acknowledgement list.
func TestAutoMergeBlocksWithdrawnAndQuarantinedPathsAndForwardsRisk(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := "automerge-block-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	steps := &Steps{Workspace: ws, DB: app}
	if steps.withdrawnOrQuarantined(ctx)("events/a.md") {
		t.Fatal("a clean workspace blocked a path")
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, query, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO knowledge_withdrawals(workspace_id,id,knowledge_uri,reason_code,withdrawn_by,generation_after)
		VALUES($1,$2,'kb://bundle/events/a','incident','ops',0)`, ws, uuid.NewString())
	blocked := steps.withdrawnOrQuarantined(ctx)
	if !blocked("events/a.md") || blocked("events/b.md") {
		t.Fatal("a withdrawn URI did not block exactly its path")
	}
	exec(`INSERT INTO release_quarantines(workspace_id,id,git_sha,reason_code,opened_by,opened_generation,invalid_digests)
		VALUES($1,$2,$3,'invalid-content','ops',0,'{"events/c.md":"abc"}'::jsonb)`, ws, uuid.NewString(), strings.Repeat("b", 40))
	blocked = steps.withdrawnOrQuarantined(ctx)
	if !blocked("events/c.md") || blocked("events/b.md") {
		t.Fatal("a quarantined path was not blocked")
	}
	exec(`INSERT INTO release_quarantines(workspace_id,id,git_sha,reason_code,opened_by,opened_generation)
		VALUES($1,$2,$3,'invalid-content','ops',0)`, ws, uuid.NewString(), strings.Repeat("c", 40))
	if !steps.withdrawnOrQuarantined(ctx)("events/b.md") {
		t.Fatal("a quarantine with unidentified content did not block everything")
	}
	if !(&Steps{Workspace: ws, DB: failingDB{errors.New("down")}}).withdrawnOrQuarantined(ctx)("events/b.md") {
		t.Fatal("a failed read did not block")
	}

	// The stored retry forwards risk and acknowledgements.
	id := uuid.NewString()
	exec(`INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,head_sha,git_pr_number,source_revisions,claim_evidence_map)
		VALUES($1,$2,ARRAY[$3]::uuid[],'medium','open','update','h',1,'[]'::jsonb,'[{"id":"c","claim":"x","ack":["Needs a person."]}]'::jsonb)`, id, ws, uuid.NewString())
	forge := &mergeRecorder{Memory: publish.NewMemory("base", map[string]string{"guide.md": "text\n"})}
	steps = &Steps{Workspace: ws, DB: app, Publisher: forge, Publication: &publication.Service{}, AutoMerge: publish.AutoMergePolicy{Enabled: true}}
	steps.considerStoredAutoMerge(ctx, id, 1)
	if len(forge.got) != 1 || forge.got[0].Risk != "medium" || !forge.got[0].NeedsConfirmation || forge.got[0].Blocked == nil {
		t.Fatalf("stored retry asked %+v", forge.got)
	}
}

// failingDB fails every workspace transaction with err.
type failingDB struct{ err error }

func (f failingDB) WithWorkspace(context.Context, string, func(context.Context, pgx.Tx) error) error {
	return f.err
}

// A failed read of the procedure note fails the open step. It must not open a
// pull request whose body lacks the mandatory guidance, and whose request
// digest a later retry would not match.
func TestReviewNoteErrorStopsThePullRequest(t *testing.T) {
	ctx := t.Context()
	if note, err := (&attempt{steps: &Steps{DB: failingDB{pgx.ErrNoRows}}, in: investigation.Input{AttemptID: "a"}}).reviewNote(ctx); err != nil || note != "" {
		t.Fatalf("no procedure decision: %q %v", note, err)
	}
	down := errors.New("database unavailable")
	if _, err := (&attempt{steps: &Steps{DB: failingDB{down}}, in: investigation.Input{AttemptID: "a"}}).reviewNote(ctx); !errors.Is(err, down) {
		t.Fatalf("a failed read was swallowed: %v", err)
	}
	repo := publish.NewMemory("base", map[string]string{"guide.md": "clean text\n"})
	at := &attempt{steps: &Steps{DB: failingDB{down}, Publisher: repo}, in: investigation.Input{GapID: "gap-1", AttemptID: "prop-1"}}
	prepared := Prepared{GapID: "gap-1", Decision: "update", PropID: "prop-1", BaseSHA: "base",
		Files: map[string]string{"guide.md": "clean text\n"},
		Proposal: curator.Proposal{Decision: "update", Claims: []curator.Claim{{Claim: "the guide"}},
			Edits: []curator.Edit{{Path: "guide.md", Old: "clean text", New: "clean text, updated"}}}}
	err := (&InvestigationActivities{}).ensurePull(ctx, at, prepared)
	if !errors.Is(err, down) {
		t.Fatalf("ensurePull = %v", err)
	}
	if _, ferr := repo.BranchFiles(ctx, "curator/prop-1"); ferr == nil {
		t.Fatal("a pull request was opened without its review note")
	}
}

// unreadableDB fails every transaction, as a database outage would.
type unreadableDB struct{}

func (unreadableDB) WithWorkspace(context.Context, string, func(context.Context, pgx.Tx) error) error {
	return errors.New("database unavailable")
}

// With the opt-in off, an audit log that cannot be read does not count as
// "never armed": the forge is still asked to disarm, with the kill switch,
// which only ever disables.
func TestUnreadableAutoMergeStateStillDisarms(t *testing.T) {
	forge := &mergeRecorder{Memory: publish.NewMemory("base", map[string]string{"guide.md": "text\n"})}
	steps := &Steps{Workspace: "ws", DB: unreadableDB{}, Publisher: forge}
	if err := steps.disarmAutoMerge(t.Context(), uuid.NewString(), 7); err != nil {
		t.Fatal(err)
	}
	if len(forge.got) != 1 || !forge.got[0].Policy.Killed || forge.got[0].Number != 7 {
		t.Fatalf("disarm asked %+v, want one kill-switch request", forge.got)
	}
	steps.considerAutoMerge(t.Context(), Prepared{PropID: uuid.NewString()}, 8, "head", true)
	if len(forge.got) != 2 || !forge.got[1].Policy.Killed || forge.got[1].Number != 8 {
		t.Fatalf("an unreadable audit log skipped the disarm: %+v", forge.got)
	}
}

// The open step reads everything the auto-merge gate needs from the stored
// proposal: risk, source revisions and conflicts, not only the edits.
func TestLoadPreparedReadsTheGateFields(t *testing.T) {
	admin, app := testutil.OpenMigrated(t)
	ctx := t.Context()
	ws := "load-prepared-" + uuid.NewString()
	if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: ws, DisplayName: ws, KnowledgeRepo: "fixture/knowledge"}); err != nil {
		t.Fatal(err)
	}
	id, gap := uuid.NewString(), uuid.NewString()
	if err := admin.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,source_revisions,conflicts,target_paths)
			VALUES($1,$2,ARRAY[$3]::uuid[],'low','draft','update','[{"location":"github://x/a.md","revision":"r","digest":"d"}]'::jsonb,'["seen"]'::jsonb,ARRAY['a.md'])`, id, ws, gap)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	at := &attempt{steps: &Steps{Workspace: ws, DB: app}, in: investigation.Input{AttemptID: id},
		loadCorpus: func(context.Context) (string, map[string]string, error) { return "base", map[string]string{}, nil }}
	got, err := at.loadPrepared(ctx, domain.Gap{ID: gap})
	if err != nil {
		t.Fatal(err)
	}
	if got.Proposal.Risk != "low" || len(got.Proposal.SourceRevisions) != 1 || got.Proposal.SourceRevisions[0].Digest != "d" ||
		len(got.Proposal.Conflicts) != 1 || len(got.Proposal.TargetPaths) != 1 {
		t.Fatalf("loaded %+v", got.Proposal)
	}
}
