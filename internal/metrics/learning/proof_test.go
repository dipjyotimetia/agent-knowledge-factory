package learning_test

import (
	"context"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
)

func (r *rig) effective(gaps ...string) map[string]bool {
	r.t.Helper()
	svc := &publication.Service{DB: r.app, Workspace: r.ws}
	out := map[string]bool{}
	for _, g := range gaps {
		ok, _, err := svc.GapEffective(context.Background(), r.ids.Gaps[g])
		if err != nil {
			r.t.Fatal(err)
		}
		out[g] = ok
	}
	return out
}

func gapState(t *testing.T, r *rig, gap string) (state, proof string, verifiedEvents int) {
	t.Helper()
	err := r.app.WithWorkspace(context.Background(), r.ws, func(ctx context.Context, tx pgxTx) error {
		if err := tx.QueryRow(ctx, `SELECT state, coalesce(proof_kind,'') FROM gap_reports WHERE id = $1`, r.ids.Gaps[gap]).Scan(&state, &proof); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT count(*) FROM gap_events WHERE gap_id = $1 AND to_state = 'verified'`, r.ids.Gaps[gap]).Scan(&verifiedEvents)
	})
	if err != nil {
		t.Fatal(err)
	}
	return
}

// 36-C: a rollback invalidates current proof without erasing the historical
// verification, and the report shows both. The count of valid proof agrees with
// the publication service's own answer, GapEffective, for every gap.
func Test36CRollbackInvalidatesCurrentProofKeepsHistory(t *testing.T) {
	r := newRig(t, 60)
	verified := func(rep learning.Report) learning.Metric { return find(t, rep, learning.VerifiedGapRate, nil) }

	before := verified(r.compute())
	counts(t, before, map[string]int64{"valid_proof_gaps": 3, "historically_verified_gaps": 5, "invalidated_proof_gaps": 1, "inactive_proof_gaps": 1, "legacy_unverified_gaps": 1})
	if *before.Numerator != 3 || *before.Denominator != 8 {
		t.Fatalf("before %d/%d", *before.Numerator, *before.Denominator)
	}
	gaps := []string{"g01", "g02", "g04", "g07", "g09", "g12"}
	eff := r.effective(gaps...)
	n := int64(0)
	for _, g := range gaps {
		if eff[g] {
			n++
		}
	}
	if n != *before.Numerator {
		t.Errorf("the report counts %d gaps with valid proof, GapEffective says %d: %v", *before.Numerator, n, eff)
	}

	// A rollback of release rel2: the proof recorded against it is invalidated by
	// the control path, and the gap's lifecycle is left alone.
	r.exec(`UPDATE gap_release_effects SET effect = 'invalidated', reason_code = 'rollback', updated_at = $3
		WHERE workspace_id = $1 AND release_id = $2 AND effect = 'effective'`, r.ws, r.ids.Releases["rel2"], at("2026-12-02T00:00:00Z"))
	after := verified(r.compute())
	counts(t, after, map[string]int64{"valid_proof_gaps": 1, "valid_retrieval_proof_gaps": 1, "valid_execution_proof_gaps": 0,
		"historically_verified_gaps": 5, "invalidated_proof_gaps": 3, "legacy_unverified_gaps": 1})
	if *after.Numerator != 1 || *after.Denominator != 8 {
		t.Errorf("after rollback %d/%d, want 1/8", *after.Numerator, *after.Denominator)
	}
	for _, g := range []string{"g07", "g12"} {
		if state, proof, events := gapState(t, r, g); state != "verified" || events != 1 || proof == "" {
			t.Errorf("%s: the rollback must not erase history: state %s proof %s verified events %d", g, state, proof, events)
		}
	}
	eff = r.effective(gaps...)
	if eff["g07"] || eff["g12"] || !eff["g01"] {
		t.Errorf("GapEffective after rollback: %v", eff)
	}
	if hist := detail(t, after, "historical_verification_rate"); !near(hist.Value, 5.0/8) {
		t.Errorf("historical verification stays %s", learning.Num(hist.Value))
	}

	// With retrieval unavailable, no proof is current, but history stands.
	r.exec(`UPDATE workspaces SET retrieval_unavailable = true WHERE id = $1`, r.ws)
	down := verified(r.compute())
	if *down.Numerator != 0 || detail(t, down, "historically_verified_gaps").Value == nil || *detail(t, down, "historically_verified_gaps").Value != 5 {
		t.Errorf("unavailable retrieval: %d valid, history %s", *down.Numerator, learning.Num(detail(t, down, "historically_verified_gaps").Value))
	}
	// A recurrence opened by the regression is a linked gap: it is counted as a
	// recurrence of the verified gap, which stays verified.
	rec := find(t, r.compute(), learning.KnowledgeRecurrenceRate, nil)
	if *rec.Numerator != 1 {
		t.Errorf("recurrence numerator %d", *rec.Numerator)
	}
}

// 36-C: execution proof and retrieval proof are different claims and are
// counted apart, and legacy verification is never counted as proof.
func Test36CProofKindsAreCountedApart(t *testing.T) {
	r := newRig(t, 60)
	m := find(t, r.compute(), learning.VerifiedGapRate, nil)
	counts(t, m, map[string]int64{"valid_retrieval_proof_gaps": 2, "valid_execution_proof_gaps": 1, "legacy_unverified_gaps": 1, "published_without_verification": 2})
	if legacy := r.effective("g09"); legacy["g09"] {
		t.Errorf("legacy verification must not be effective")
	}
}
