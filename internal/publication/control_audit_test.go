package publication

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func (f *controlFixture) verifiedGap(t *testing.T, proof, release string) string {
	t.Helper()
	id := uuid.NewString()
	f.tamper(t, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,
		dedupe_signature,failure_signature,proof_kind) VALUES ($2::uuid,$1,'fixture','test','stale-instruction','s','o','e',$2::text,'verified',$2::text,$2::text,$3)`, id, proof)
	if release != "" {
		f.tamper(t, `INSERT INTO gap_release_effects(workspace_id,gap_id,release_id,proof_kind,effect) VALUES ($1,$2,$3,'retrieval','effective')`, id, release)
	}
	return id
}

// 25-F: a rollback or quarantine withdraws proof for the release being served
// without rewriting the gap lifecycle. A verified gap with no release proof is
// never presented as current proof. A confirmed regression opens a linked recurrence gap.
func Test25FRollbackWithdrawsProofWithoutResettingGaps(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	b := f.publish(t, blueAlpha)
	provenOnB := f.verifiedGap(t, "retrieval", b.ReleaseID)
	provenOnA := f.verifiedGap(t, "retrieval", f.base.ReleaseID)
	unproven := f.verifiedGap(t, "retrieval", "")
	effective := func(id string) (bool, string) {
		t.Helper()
		ok, why, err := f.svc.GapEffective(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return ok, why
	}
	if ok, _ := effective(provenOnB); !ok {
		t.Fatal("proof on the serving release must be effective")
	}
	if ok, why := effective(unproven); ok || why != "no-current-proof" {
		t.Fatalf("a gap without release proof presented as effective: %t %s", ok, why)
	}
	if _, err := f.control.Rollback(ctx, f.req(b.Generation, "regression-confirmed", f.base.SHA)); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	if ok, why := effective(provenOnB); ok || why != "inactive" {
		t.Fatalf("withdrawn proof: %t %s", ok, why)
	}
	if ok, _ := effective(provenOnA); !ok {
		t.Fatal("proof for the release still being served must remain effective")
	}
	var state, proof string
	if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT state,proof_kind FROM gap_reports WHERE id=$1`, provenOnB).Scan(&state, &proof)
	}); err != nil || state != domain.StateVerified || proof != "retrieval" {
		t.Fatalf("gap lifecycle was rewritten: %q %q %v", state, proof, err)
	}
	recurrences := `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND recurrence_of=$2 AND state='new'`
	if f.count(t, recurrences, provenOnB) != 1 || f.count(t, recurrences, provenOnA) != 0 || f.count(t, recurrences, unproven) != 0 {
		t.Fatal("recurrence gaps are wrong")
	}
	if f.count(t, `SELECT count(*) FROM gap_events e JOIN gap_reports g ON (g.workspace_id,g.id)=(e.workspace_id,e.gap_id)
		WHERE e.workspace_id=$1 AND g.recurrence_of=$2 AND e.from_state IS NULL AND e.to_state='new'`, provenOnB) != 1 {
		t.Fatal("recurrence gap has no creation event")
	}
	status, err := f.svc.Status(ctx)
	if err != nil || status.Proofs.Effective != 1 || status.Proofs.Inactive != 1 || status.Proofs.Invalidated != 0 {
		t.Fatalf("status %+v %v", status, err)
	}
	// A replayed command does not duplicate recurrence gaps.
	if res, err := f.control.Rollback(ctx, f.req(b.Generation, "regression-confirmed", f.base.SHA)); err != nil || !res.Replayed {
		t.Fatalf("replay %+v %v", res, err)
	}
	if f.count(t, recurrences, provenOnB) != 1 {
		t.Fatal("replay created another recurrence gap")
	}
	f.verifyAudit(t)
}

func Test25FQuarantineInvalidatesProofAndIsAudited(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	b := f.publish(t, blueAlpha)
	gap := f.verifiedGap(t, "retrieval", b.ReleaseID)
	if _, err := f.control.Quarantine(ctx, f.req(b.Generation, "incident", b.SHA)); err != nil {
		t.Fatal(err)
	}
	if ok, why, err := f.svc.GapEffective(ctx, gap); err != nil || ok || why != "invalidated" {
		t.Fatalf("%t %s %v", ok, why, err)
	}
	// Prior verified events remain historical.
	if f.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND id=$2 AND state='verified'`, gap) != 1 {
		t.Fatal("verified state was reset")
	}
	f.verifyAudit(t)
	if f.count(t, `SELECT count(*) FROM audit_events WHERE workspace_id=$1 AND action='publication-quarantine' AND actor='ops-alice'`) != 1 {
		t.Fatal("quarantine was not audited with the operator identity")
	}
}

// 25-F: control events are immutable even for a superuser.
func Test25FControlEventsAreImmutable(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	if _, err := f.control.Hold(ctx, ControlRequest{Reason: "incident"}); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`UPDATE publication_control_events SET actor='someone-else' WHERE workspace_id=$1`,
		`DELETE FROM publication_control_events WHERE workspace_id=$1`,
	} {
		err := f.admin.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, statement, f.svc.Workspace)
			return err
		})
		if err == nil {
			t.Fatalf("%s succeeded", statement)
		}
	}
	if _, err := f.control.Quarantine(ctx, f.req(f.baseline(t).Generation, "other", strings.Repeat("d", 40))); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`UPDATE release_quarantines SET git_sha=repeat('f',40) WHERE workspace_id=$1`,
		`DELETE FROM release_quarantines WHERE workspace_id=$1`,
	} {
		err := f.admin.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, statement, f.svc.Workspace)
			return err
		})
		if err == nil {
			t.Fatalf("%s succeeded", statement)
		}
	}
}

func pgCode(err error) string {
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pg.Code
	}
	return ""
}

// 25-G: the runtime database role cannot perform control actions.
func Test25GRuntimeRoleCannotControlPublication(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	if _, err := f.control.Hold(ctx, ControlRequest{Reason: "incident"}); err != nil {
		t.Fatal(err)
	}
	run := func(statement string, args ...any) error {
		return f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, statement, append([]any{f.svc.Workspace}, args...)...)
			return err
		})
	}
	if err := run(`UPDATE workspaces SET publication_hold=false WHERE id=$1`); pgCode(err) != "42501" {
		t.Fatalf("runtime role lifted a hold: %v", err)
	}
	if err := run(`INSERT INTO release_quarantines(workspace_id,id,git_sha,reason_code,opened_by,opened_generation)
		VALUES ($1,$2,$3,'incident','runtime',0)`, uuid.NewString(), strings.Repeat("e", 40)); pgCode(err) != "42501" {
		t.Fatalf("runtime role wrote a quarantine: %v", err)
	}
	for _, kind := range []string{"rollback", "resume", "quarantine", "clear-quarantine"} {
		if err := run(`INSERT INTO publication_control_events(workspace_id,id,kind,outcome,actor,reason_code,generation_before,generation_after,request_digest)
			VALUES ($1,$2,$3,'applied','runtime','incident',0,1,$4)`, uuid.NewString(), kind, strings.Repeat("0", 64)); pgCode(err) != "42501" {
			t.Fatalf("runtime role recorded %s: %v", kind, err)
		}
	}
	if err := run(`UPDATE gap_release_effects SET effect='effective' WHERE workspace_id=$1`); pgCode(err) != "42501" {
		t.Fatalf("runtime role rewrote proof: %v", err)
	}
	if err := run(`UPDATE publication_control_events SET actor='x' WHERE workspace_id=$1`); pgCode(err) != "42501" {
		t.Fatalf("runtime role rewrote the event log: %v", err)
	}
	// While held it cannot move the active release or re-enable retrieval
	// (workspaces_held_pointer_guard), even without lifting the hold.
	for name, statement := range map[string]string{
		"cleared the active release":    `UPDATE workspaces SET active_release_id=NULL,active_publication_receipt_id=NULL WHERE id=$1`,
		"rewrote the last safe release": `UPDATE workspaces SET last_safe_release_id=gen_random_uuid() WHERE id=$1`,
	} {
		if err := run(statement); pgCode(err) != "42501" {
			t.Fatalf("runtime role %s under a hold: %v", name, err)
		}
	}
	if err := run(`UPDATE workspaces SET retrieval_unavailable=true WHERE id=$1`); err != nil {
		t.Fatalf("runtime role could not disable retrieval: %v", err)
	}
	if err := run(`UPDATE workspaces SET retrieval_unavailable=false WHERE id=$1`); pgCode(err) != "42501" {
		t.Fatalf("runtime role re-enabled retrieval under a hold: %v", err)
	}
	// It may still place a hold, which only restricts publication.
	if err := run(`UPDATE workspaces SET publication_hold=true WHERE id=$1`); err != nil {
		t.Fatalf("runtime role could not hold: %v", err)
	}
	operator, err := NewOperator("ops-alice")
	if err != nil {
		t.Fatal(err)
	}
	asRuntime, err := NewControl(f.svc, operator)
	if err != nil {
		t.Fatal(err)
	}
	gen := f.baseline(t).Generation
	for name, call := range map[string]func() error{
		"hold":       func() error { _, err := asRuntime.Hold(ctx, ControlRequest{Reason: "incident"}); return err },
		"rollback":   func() error { _, err := asRuntime.Rollback(ctx, f.req(gen, "incident", f.base.SHA)); return err },
		"resume":     func() error { _, err := asRuntime.Resume(ctx, f.req(gen, "incident", "")); return err },
		"quarantine": func() error { _, err := asRuntime.Quarantine(ctx, f.req(gen, "incident", f.base.SHA)); return err },
		"clear":      func() error { _, err := asRuntime.ClearQuarantine(ctx, f.req(gen, "incident", f.base.SHA)); return err },
	} {
		if err := call(); !errors.Is(err, ErrOperatorRole) {
			t.Errorf("%s with the runtime role: %v", name, err)
		}
	}
	if got := f.baseline(t); got.Generation != gen {
		t.Fatalf("a refused command changed state: %+v", got)
	}
}

func Test25GOperatorIdentityComesFromConfiguration(t *testing.T) {
	for _, id := range []string{"", "publication", "Publication-Worker", "migration", "system", "has space", strings.Repeat("a", 129)} {
		if _, err := NewOperator(id); !errors.Is(err, ErrControlInput) {
			t.Errorf("operator %q accepted: %v", id, err)
		}
	}
	if op, err := NewOperator("ops-alice@example.com"); err != nil || op.ID() != "ops-alice@example.com" {
		t.Fatalf("%+v %v", op, err)
	}
	if _, err := NewControl(nil, Operator{}); !errors.Is(err, ErrOperatorRole) {
		t.Fatalf("control without identity: %v", err)
	}
	// The only operator-reachable identity setter is NewOperator. The audited
	// actor is whatever it was given, never a request field.
	f := newControlFixture(t)
	res, err := f.control.Hold(t.Context(), ControlRequest{Reason: "incident"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.events(t); len(got) != 1 || got[0].actor != "ops-alice" || res.EventID == "" {
		t.Fatalf("events %+v", got)
	}
}

// mutationForge fails the test on any attempt to write to Git.
type mutationForge struct {
	*publish.Memory
	t *testing.T
}

func (g mutationForge) CreatePullRequest(context.Context, publish.Request) (publish.Result, error) {
	g.t.Error("control plane attempted a Git write")
	return publish.Result{}, errors.New("blocked")
}

// 25-G: operator commands are idempotent, validate their input and never
// mutate Git.
func Test25GCommandsAreIdempotentAndNeverWriteToGit(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	f.useForge(mutationForge{Memory: f.forge, t: t})
	b := f.publish(t, blueAlpha)
	headBefore, filesBefore := f.forge.Files(), f.forge.Files()
	shaBefore, err := f.forge.DefaultHead(ctx)
	if err != nil {
		t.Fatal(err)
	}

	first, err := f.control.Hold(ctx, ControlRequest{Reason: "incident", Note: "investigating bad answer"})
	if err != nil || first.NoChange || first.Generation != b.Generation+1 {
		t.Fatalf("hold %+v %v", first, err)
	}
	second, err := f.control.Hold(ctx, ControlRequest{Reason: "incident", Note: "investigating bad answer"})
	if err != nil || !second.NoChange || second.Generation != first.Generation {
		t.Fatalf("hold again %+v %v", second, err)
	}
	if _, err := f.control.Hold(ctx, ControlRequest{Reason: "incident", ExpectedGeneration: new(b.Generation)}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale hold: %v", err)
	}
	q := f.req(first.Generation, "incident", b.SHA)
	one, err := f.control.Quarantine(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	two, err := f.control.Quarantine(ctx, q)
	if err != nil || !two.Replayed || two.EventID != one.EventID || two.Generation != one.Generation {
		t.Fatalf("replay %+v %v", two, err)
	}
	if n := f.count(t, `SELECT count(*) FROM release_quarantines WHERE workspace_id=$1`); n != 1 {
		t.Fatalf("%d quarantine rows", n)
	}
	// A different payload at the same generation is a conflict, not a replay.
	if _, err := f.control.Quarantine(ctx, f.req(first.Generation, "bad-release", b.SHA)); !errors.Is(err, ErrGeneration) {
		t.Fatalf("conflicting retry: %v", err)
	}
	if _, err := f.control.ClearQuarantine(ctx, f.req(one.Generation, "false-positive", b.SHA)); err != nil {
		t.Fatal(err)
	}
	if f.count(t, `SELECT count(*) FROM publication_control_events WHERE workspace_id=$1 AND outcome='applied'`) != 3 {
		t.Fatal("applied event count")
	}
	// Input hygiene: stable reason codes, bounded notes, no secret-shaped text.
	for name, req := range map[string]ControlRequest{
		"free text reason": {Reason: "because I said so"},
		"secret in note":   {Reason: "incident", Note: "token ghp_" + strings.Repeat("a", 36)},
		"long note":        {Reason: "incident", Note: strings.Repeat("n", 201)},
		"control char":     {Reason: "incident", Note: "line\nbreak"},
	} {
		before := f.baseline(t)
		if _, err := f.control.Hold(ctx, req); !errors.Is(err, ErrControlInput) {
			t.Errorf("%s: %v", name, err)
		}
		if f.baseline(t) != before {
			t.Errorf("%s changed state", name)
		}
	}
	if f.count(t, `SELECT count(*) FROM publication_control_events WHERE workspace_id=$1 AND note LIKE '%ghp_%'`) != 0 {
		t.Fatal("a secret-shaped note was stored")
	}
	// Git still holds exactly what the human merged.
	shaAfter, err := f.forge.DefaultHead(ctx)
	if err != nil || shaAfter != shaBefore || len(f.forge.Files()) != len(filesBefore) {
		t.Fatalf("Git head moved %s -> %s (%v)", shaBefore, shaAfter, err)
	}
	for path, body := range f.forge.Files() {
		if headBefore[path] != body {
			t.Fatalf("Git tree changed at %s", path)
		}
	}
	f.verifyAudit(t)
}

// Done criterion: only the operator CLI can construct a control plane. The
// HTTP API, MCP server, workflows and workers hold a Service, which has no
// control methods.
func Test25GOnlyTheOperatorCLIConstructsControl(t *testing.T) {
	root := filepath.Join("..", "..")
	var offenders []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "docs", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		slashed := filepath.ToSlash(path)
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") ||
			strings.Contains(slashed, "internal/publication/") || strings.Contains(slashed, "cmd/kfactory/") {
			return nil
		}
		raw, err := os.ReadFile(path) // #nosec G304 G122 -- test reads repository sources
		if err != nil {
			return err
		}
		if text := string(raw); strings.Contains(text, "NewControl(") || strings.Contains(text, "publication.Control") || strings.Contains(text, "publication.NewOperator") {
			offenders = append(offenders, slashed)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) != 0 {
		t.Fatalf("control plane constructed outside the operator CLI: %v", offenders)
	}
}

// 25-F: the real reconciliation path binds retrieval proof to the release it
// was measured on, and a rollback withdraws that proof without touching the
// gap lifecycle.
func Test25FReconciledProofIsBoundToItsReleaseAndWithdrawnByRollback(t *testing.T) {
	f := newControlFixture(t)
	ctx := t.Context()
	suite, err := evaluations.Load(f.svc.CasesPath)
	if err != nil {
		t.Fatal(err)
	}
	suite = append(suite, evaluations.Case{ID: "target-blue", Kind: "documentation-gap", RetrievalQuery: "pipeline protocol marker", Answer: "blue", Extract: "contains"})
	raw, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.svc.CasesPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// Re-promote A so that the baseline was measured with the targeted case.
	id := uuid.NewString()
	prop := curator.Proposal{
		Decision:        "update",
		Edits:           []curator.Edit{{Path: "alpha.md", Old: "marker is `teal`", New: "marker is `blue`", ClaimIDs: []string{"c1"}}},
		Claims:          []curator.Claim{quoteClaim("policy", bluePolicy, "blue")},
		SourceRevisions: []curator.Source{{Location: "github://fixture/sources/policy.md", Revision: strings.Repeat("b", 40), Digest: curator.DigestOf(bluePolicy)}},
	}
	headNow, err := f.forge.DefaultHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := f.forge.CreatePullRequest(ctx, publish.Request{ExpectedBase: headNow, Branch: "curator/" + id, Files: map[string]string{
		"alpha.md": strings.ReplaceAll(f.files["alpha.md"], "`teal`", "`blue`")}})
	if err != nil {
		t.Fatal(err)
	}
	seedProposal(t, f.svc, id, f.base.SHA, prop, pr)
	f.tamper(t, `INSERT INTO gap_retrieval_cases(workspace_id,gap_id,case_id) VALUES ($1,$2::uuid,'target-blue')`, id)
	head, err := f.forge.HumanMerge(pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	// The suite changed, so the worker first re-evaluates A under it.
	for range 3 {
		if _, err := f.svc.RequestRelease(ctx, Request{Trigger: "pr-merge", PRNumber: pr.Number}); err != nil {
			t.Fatal(err)
		}
		if done, err := f.svc.Process(ctx); !done || err != nil {
			t.Fatalf("process %t %v", done, err)
		}
		if f.baseline(t).SHA == head {
			break
		}
	}
	active := f.baseline(t)
	if active.SHA != head {
		t.Fatalf("release %s was not promoted (active %s)", head, active.SHA)
	}
	ok, why, err := f.svc.GapEffective(ctx, id)
	if err != nil || !ok || why != "effective" {
		t.Fatalf("proof for the serving release: %t %q %v", ok, why, err)
	}
	var state, proof, effectRelease string
	if err := f.svc.DB.WithWorkspace(ctx, f.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT state,proof_kind FROM gap_reports WHERE id=$1`, id).Scan(&state, &proof); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT release_id::text FROM gap_release_effects WHERE gap_id=$1`, id).Scan(&effectRelease)
	}); err != nil || state != domain.StateVerified || proof != "retrieval" || effectRelease != active.ReleaseID {
		t.Fatalf("state=%q proof=%q release=%q (active %q): %v", state, proof, effectRelease, active.ReleaseID, err)
	}
	if _, err := f.control.Rollback(ctx, f.req(active.Generation, "maintenance", f.base.SHA)); err != nil {
		t.Fatal(err)
	}
	if ok, why, err = f.svc.GapEffective(ctx, id); err != nil || ok || why != "inactive" {
		t.Fatalf("after rollback: %t %q %v", ok, why, err)
	}
	if f.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND id=$2 AND state='verified'`, id) != 1 {
		t.Fatal("rollback rewrote a verified gap")
	}
	if f.count(t, `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND recurrence_of IS NOT NULL`) != 0 {
		t.Fatal("a routine rollback is not a confirmed regression")
	}
}
