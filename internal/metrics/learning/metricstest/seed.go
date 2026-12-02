package metricstest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// IDs are the identifiers a seeded workspace holds, by fixture name.
type IDs struct {
	Gaps, Proposals, Comparisons, Releases map[string]string
	// Digests maps a fixture name (a dataset or a runner configuration) to the
	// SHA-256 digest the seeded rows use.
	Digests map[string]string
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func id(ws, kind, name string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(ws+"/"+kind+"/"+name)).String()
}

// Resolve replaces the {name} placeholders of an expected cohort with the
// digests of a seeded workspace.
func (ids IDs) Resolve(cohort map[string]string) map[string]string {
	if cohort == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range cohort {
		if strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") {
			v = ids.Digests[strings.Trim(v, "{}")]
		}
		out[k] = v
	}
	return out
}

// Seed writes the fixture into the workspace. Runs go through the real
// experience ingestion and reducer, with an injected receive clock, so the
// duplicate, conflicting and late runs of the fixture are handled by production
// code. Everything else is written as the rows the factory's own writers leave.
// admin is the installer connection, because some receipts are written only by
// the operator or the publication worker in production.
func (f Fixture) Seed(t testing.TB, admin, app *postgres.DB, ws string) IDs {
	t.Helper()
	ctx := context.Background()
	ids := IDs{Gaps: map[string]string{}, Proposals: map[string]string{}, Comparisons: map[string]string{}, Releases: map[string]string{}, Digests: map[string]string{}}
	f.ingestRuns(t, app, ws)
	exec := func(fn func(ctx context.Context, tx pgx.Tx) error) {
		t.Helper()
		if err := admin.WithWorkspace(ctx, ws, fn); err != nil {
			t.Fatalf("seed metrics fixture: %v", err)
		}
	}
	exec(func(ctx context.Context, tx pgx.Tx) error {
		if err := f.seedReceiptsAndReleases(ctx, tx, ws, &ids); err != nil {
			return err
		}
		for _, step := range []func(context.Context, pgx.Tx, string, *IDs) error{
			f.seedCandidates, f.seedFeedback, f.seedRetrieval, f.seedGaps, f.seedProposals, f.seedIncidents, f.seedReplay, f.seedEffects,
		} {
			if err := step(ctx, tx, ws, &ids); err != nil {
				return err
			}
		}
		return nil
	})
	return ids
}

func (f Fixture) clockOf(r Run) time.Time {
	if r.ReceivedAt != nil {
		return *r.ReceivedAt
	}
	return r.CompletedAt.Add(time.Second)
}

func one(n int64) *int64 { return &n }

func (f Fixture) envelopes(r Run) []experience.Envelope {
	release := f.RunReleases[r.Release]
	var out []experience.Envelope
	seq := int64(0)
	at := r.CompletedAt.Add(-time.Duration(5+r.Corrections) * time.Second)
	add := func(kind experience.EventType, tag string, fill func(*experience.Envelope)) {
		env := experience.Envelope{SchemaVersion: one(1), ClientEventID: fmt.Sprintf("%s-%s-%d", r.ID, tag, seq), RunID: r.ID, EventType: kind,
			OccurredAt: at.Format(time.RFC3339Nano), Sequence: one(seq)}
		if fill != nil {
			fill(&env)
		}
		out = append(out, env)
		seq++
		at = at.Add(time.Second)
	}
	add(experience.TypeRunStarted, "start", func(e *experience.Envelope) {
		e.TaskKind = r.Task
		e.Attributes = &experience.Attributes{AgentVersion: "fixture-1", ActiveRevision: release}
	})
	for n := 0; n < r.Corrections; n++ {
		add(experience.TypeHumanCorrected, "corr", nil)
	}
	if r.Incomplete {
		return out
	}
	at = r.CompletedAt
	add(experience.TypeRunCompleted, "done", func(e *experience.Envelope) {
		e.Outcome = experience.Outcome(r.Outcome)
		if r.Check != "" {
			e.Attributes = &experience.Attributes{CheckRef: "check-" + r.ID, CheckOutcome: experience.Outcome(r.Check)}
		}
	})
	if r.ConflictingOutcome != "" {
		add(experience.TypeRunCompleted, "done", func(e *experience.Envelope) { e.Outcome = experience.Outcome(r.ConflictingOutcome) })
	}
	return out
}

func (f Fixture) ingestRuns(t testing.TB, app *postgres.DB, ws string) {
	t.Helper()
	cfg := config.Experience{Enabled: true, AllowCorrectionText: true, RateEventsPerMinute: 100000, MaxEventsPerRun: 100}
	svc := experience.NewService(app, cfg)
	runs := append([]Run(nil), f.Runs...)
	sort.SliceStable(runs, func(i, j int) bool { return f.clockOf(runs[i]).Before(f.clockOf(runs[j])) })
	for _, r := range runs {
		raw, err := json.Marshal(map[string]any{"schema_version": 1, "events": f.envelopes(r)})
		if err != nil {
			t.Fatal(err)
		}
		deliveries := max(r.Deliveries, 1)
		for n := 0; n < deliveries; n++ {
			svc.Clock = func() time.Time { return f.clockOf(r).Add(time.Duration(n) * time.Millisecond) }
			res, err := svc.IngestNative(context.Background(), auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "fixture-" + r.ID}, raw)
			if err != nil {
				t.Fatalf("ingest %s: %v", r.ID, err)
			}
			for _, rc := range res.Receipts {
				if rc.Status == experience.StatusRejected {
					t.Fatalf("ingest %s: rejected %s", r.ID, rc.Reason)
				}
			}
		}
	}
}

func (f Fixture) seedCandidates(ctx context.Context, tx pgx.Tx, ws string, _ *IDs) error {
	for _, c := range f.Candidates {
		cid := id(ws, "candidate", c.ID)
		sig := digest("candidate/" + ws + c.ID)
		var dismissedAt, dismissedBy, dismissReason any
		if c.Status == "dismissed" {
			dismissedAt, dismissedBy, dismissReason = c.EligibleAt, "fixture-operator", "not-knowledge"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO learning_candidates(workspace_id,id,detector_version,kind,signature,family,task_kind,failure_class,entity,observed_release,
				window_start,first_seen,last_seen,severity,status,eligible_at,dismissed_at,dismissed_by,dismiss_reason_code)
			VALUES($1,$2,1,'recurring-knowledge-failure',$3,$4,'fixture','check_failed','kb://banking/fixture','unknown',$5,$5,$5,'medium',$6,$5,$7,$8,$9)`,
			ws, cid, sig, digest("family/"+c.ID), c.EligibleAt, c.Status, dismissedAt, dismissedBy, dismissReason); err != nil {
			return err
		}
		for i, s := range c.Signals {
			if _, err := tx.Exec(ctx, `INSERT INTO candidate_signals(workspace_id,candidate_id,event_id,detector_version,signature,run_id,actor_id,reason_code,counted,release,occurred_at)
				VALUES($1,$2,$3,1,$4,$5,$6,'check_failed',$7,'unknown',$8)`,
				ws, cid, id(ws, "signal", fmt.Sprintf("%s/%d", c.ID, i)), sig, s.Run, "fixture-"+s.Run, s.Counted, c.EligibleAt); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f Fixture) seedFeedback(ctx context.Context, tx pgx.Tx, ws string, _ *IDs) error {
	for _, fb := range f.Feedback {
		fid := id(ws, "feedback", fb.Run)
		if _, err := tx.Exec(ctx, `INSERT INTO feedback(id,workspace_id,knowledge_uri,revision,observation,agent_run_id,created_at,actor_id,actor_role,channel,source_event_id,observation_digest)
			VALUES($1,$2,'kb://banking/fixture','unknown','',$3,$4,$5,'agent','experience',$6,$7)`,
			fid, ws, fb.Run, fb.CreatedAt, "fixture-"+fb.Run, "event-"+fb.Run, digest("feedback/"+fb.Run)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO feedback_classifications(workspace_id,feedback_id,seq,kind,scope,scope_id,valid_from,authority,confidence_reason,status,classifier,classifier_version)
			VALUES($1,$2,1,$3,'task',$4,$5,'unverified','fixture','classified','deterministic','fixture-1')`, ws, fid, fb.Kind, fb.Run, fb.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

func (f Fixture) seedRetrieval(ctx context.Context, tx pgx.Tx, ws string, _ *IDs) error {
	for i, r := range f.Retrieval {
		if _, err := tx.Exec(ctx, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count,created_at) VALUES($1,$2,'[fixture]',$3,$4)`,
			id(ws, "query", fmt.Sprint(i)), ws, r.Hits, r.At); err != nil {
			return err
		}
	}
	return nil
}

func (f Fixture) seedGaps(ctx context.Context, tx pgx.Tx, ws string, ids *IDs) error {
	for _, g := range f.Gaps {
		gid := id(ws, "gap", g.ID)
		ids.Gaps[g.ID] = gid
		var proof any
		if g.ProofKind != "" {
			proof = g.ProofKind
		}
		if _, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,client_event_id,state,dedupe_signature,
				failure_signature,proof_kind,created_at,updated_at)
			VALUES($1,$2,'fixture',$3,'fixture','fixture','fixture','fixture',$4,$5,$6,$6,$7,$8,$8)`,
			gid, ws, g.Task, g.ID, g.State, digest("gap/"+ws+g.ID), proof, g.CreatedAt); err != nil {
			return err
		}
		for i, e := range g.Events {
			if _, err := tx.Exec(ctx, `INSERT INTO gap_events(id,workspace_id,gap_id,to_state,actor,reason,created_at) VALUES($1,$2,$3,$4,'fixture','fixture',$5)`,
				id(ws, "gap-event", fmt.Sprintf("%s/%d", g.ID, i)), ws, gid, e.To, e.At); err != nil {
				return err
			}
		}
	}
	for _, g := range f.Gaps {
		if g.CanonicalOf != "" {
			if _, err := tx.Exec(ctx, `UPDATE gap_reports SET canonical_gap_id=$3 WHERE workspace_id=$1 AND id=$2`, ws, ids.Gaps[g.ID], ids.Gaps[g.CanonicalOf]); err != nil {
				return err
			}
		}
		if g.RecurrenceOf != "" {
			if _, err := tx.Exec(ctx, `UPDATE gap_reports SET recurrence_of=$3 WHERE workspace_id=$1 AND id=$2`, ws, ids.Gaps[g.ID], ids.Gaps[g.RecurrenceOf]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f Fixture) seedReceiptsAndReleases(ctx context.Context, tx pgx.Tx, ws string, ids *IDs) error {
	for _, r := range f.Receipts {
		cid := id(ws, "receipt", r.ID)
		// Each regression is a critical case that passed at baseline and fails
		// in the candidate. A critical case that failed in both is a failure,
		// not a regression, and must not be counted.
		before, after := []any{map[string]any{"id": "always-failing", "critical": true, "passed": false}},
			[]any{map[string]any{"id": "always-failing", "critical": true, "passed": false}}
		for i := range r.CriticalRegressions {
			cid := fmt.Sprintf("critical-%d", i)
			before = append(before, map[string]any{"id": cid, "critical": true, "passed": true})
			after = append(after, map[string]any{"id": cid, "critical": true, "passed": false})
		}
		results, err := json.Marshal([2]map[string]any{
			{"Passed": len(before) - 1, "Failed": 1, "CriticalRegressions": 1, "Results": before},
			{"Passed": 0, "Failed": len(after), "CriticalRegressions": len(after), "Results": after},
		})
		if err != nil {
			return err
		}
		sha := strings.Repeat("c", 40)
		if rel, ok := f.Releases[r.Release]; ok {
			sha = rel.GitSHA
		}
		if _, err := tx.Exec(ctx, `INSERT INTO publication_receipts(workspace_id,candidate_id,lease_token,baseline_sha,generation,git_sha,tree_digest,policy_digest,dataset_digest,
				evaluator_digest,outcome,reason,results,created_at)
			VALUES($1,$2,0,'',0,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
			ws, cid, sha, digest("tree/"+r.ID), digest("policy"), digest("dataset"), digest("evaluator"), r.Outcome, r.Reason, results, r.CreatedAt); err != nil {
			return err
		}
		if r.Release == "" {
			continue
		}
		rid := id(ws, "release", r.Release)
		ids.Releases[r.Release] = rid
		if _, err := tx.Exec(ctx, `INSERT INTO knowledge_releases(workspace_id,id,repository,git_sha,tree_digest,policy_digest,dataset_digest,receipt_id)
			VALUES($1,$2,'fixture/knowledge',$3,$4,$5,$6,$7)`, ws, rid, sha, digest("tree/"+r.ID), digest("policy"), digest("dataset"), cid); err != nil {
			return err
		}
	}
	return nil
}

func (f Fixture) seedProposals(ctx context.Context, tx pgx.Tx, ws string, ids *IDs) error {
	for _, p := range f.Proposals {
		pid := id(ws, "proposal", p.ID)
		ids.Proposals[p.ID] = pid
		gapIDs := make([]string, len(p.Gaps))
		for i, g := range p.Gaps {
			gapIDs[i] = ids.Gaps[g]
		}
		pr := 0
		if p.PR != nil {
			pr = *p.PR
		}
		status := "open"
		if p.MergedAt != nil {
			status = "merged"
		}
		if p.PR == nil {
			status = "draft"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO proposals(id,workspace_id,gap_ids,risk_level,approval_status,decision,model_name,input_tokens,output_tokens,git_pr_number,created_at,updated_at)
			VALUES($1,$2,$3::uuid[],'low',$4,'update',$5,$6,$7,$8,$9,$9)`,
			pid, ws, gapIDs, status, p.Model, p.InputTokens, p.OutputTokens, pr, p.CreatedAt); err != nil {
			return err
		}
		if p.MergedAt != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO proposal_merge_links(workspace_id,proposal_id,pr_number,merge_sha,release_id,head_sha,recorded_at)
				VALUES($1,$2,$3,$4,$5,$6,$7)`, ws, pid, *p.PR, strings.Repeat("d", 40), ids.Releases[p.Release], strings.Repeat("e", 40), *p.MergedAt); err != nil {
				return err
			}
		}
		if p.Attempt != nil {
			aid := id(ws, "attempt", p.ID)
			if _, err := tx.Exec(ctx, `INSERT INTO investigation_attempts(workspace_id,id,gap_id,policy_version,state,proposal_id) VALUES($1,$2,$3,'fixture','completed',$4)`,
				ws, aid, gapIDs[0], pid); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO curator_budgets(workspace_id,attempt_id,max_model_calls,max_source_fetches,max_tokens,max_tool_steps,max_wall_ms,max_evidence_bytes,
					max_output_tokens,model_calls,tokens_committed,started_at,deadline_at)
				VALUES($1,$2,4,10,20000,10,60000,65536,2000,$3,$4,$5::timestamptz,$5::timestamptz + interval '1 minute')`,
				ws, aid, p.Attempt.ModelCalls, p.Attempt.InputTokens+p.Attempt.OutputTokens, p.CreatedAt); err != nil {
				return err
			}
			if p.Attempt.ModelCalls > 0 {
				if _, err := tx.Exec(ctx, `INSERT INTO curator_actions(workspace_id,attempt_id,seq,step,try,kind,name,input_tokens,output_tokens,outcome)
					VALUES($1,$2,0,0,0,'model','fixture-model',$3,$4,'ok')`, ws, aid, p.Attempt.InputTokens, p.Attempt.OutputTokens); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (f Fixture) seedIncidents(ctx context.Context, tx pgx.Tx, ws string, _ *IDs) error {
	for i, q := range f.Quarantines {
		if _, err := tx.Exec(ctx, `INSERT INTO release_quarantines(workspace_id,id,git_sha,reason_code,opened_at,opened_by,opened_generation) VALUES($1,$2,$3,'invalid-content',$4,'fixture-operator',0)`,
			ws, id(ws, "quarantine", fmt.Sprint(i)), fmt.Sprintf("%040x", i+1), q.At); err != nil {
			return err
		}
	}
	if len(f.Revocations) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO source_connections(id,workspace_id,provider,scope,credential_ref,source_id) VALUES($1,$2,'github','{}'::jsonb,'','fixture-source')`,
		id(ws, "source", "fixture"), ws); err != nil {
		return err
	}
	for i, r := range f.Revocations {
		if _, err := tx.Exec(ctx, `INSERT INTO revocation_events(workspace_id,id,source_id,kind,reason_code,actor,affected_items,links_complete,generation_before,generation_after,created_at)
			VALUES($1,$2,'fixture-source','source-denied','source-denied','fixture-operator',$3,true,0,0,$4)`, ws, id(ws, "revocation", fmt.Sprint(i)), r.AffectedItems, r.At); err != nil {
			return err
		}
	}
	return nil
}

func (f Fixture) seedReplay(ctx context.Context, tx pgx.Tx, ws string, ids *IDs) error {
	rp := f.Replay
	if rp.Dataset.ID == "" {
		return nil
	}
	dataset := digest("dataset/" + rp.Dataset.ID)
	ids.Digests[rp.Dataset.ID] = dataset
	critical := 0
	for _, c := range rp.Dataset.Cases {
		if c.Critical {
			critical++
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO execution_datasets(workspace_id,digest,name,dataset_version,fixture_version,schema_version,case_count,critical_count,held_out_count)
		VALUES($1,$2,$3,'1','1',1,$4,$5,0)`, ws, dataset, rp.Dataset.Name, len(rp.Dataset.Cases), critical); err != nil {
		return err
	}
	for _, c := range rp.Dataset.Cases {
		if _, err := tx.Exec(ctx, `INSERT INTO execution_cases(workspace_id,dataset_digest,case_id,case_digest,task_kind,split,critical,risk_class,fixture_id)
			VALUES($1,$2,$3,$4,$5,'development',$6,'low','fixture')`, ws, dataset, c.ID, digest("case/"+c.ID), c.TaskKind, c.Critical); err != nil {
			return err
		}
	}
	for name, r := range rp.Runners {
		ids.Digests[r.AgentConfig] = digest("agent/" + r.AgentConfig)
		ids.Digests[r.ToolConfig] = digest("tool/" + r.ToolConfig)
		_ = name
	}
	for _, c := range rp.Comparisons {
		runner := rp.Runners[c.Runner]
		cid := id(ws, "comparison", c.ID)
		ids.Comparisons[c.ID] = cid
		if _, err := tx.Exec(ctx, `INSERT INTO execution_comparisons(workspace_id,id,evaluation_key,request_digest,dataset_digest,candidate_kind,candidate_id,candidate_sha,runner_kind,runner_digest,
				agent_config_digest,tool_config_digest,model_id,seed_policy,repetitions,generation,mode,created_by)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'none',$14,0,$15,'fixture')`,
			ws, cid, "eval-"+c.ID, digest("request/"+c.ID), dataset, c.CandidateKind, id(ws, "candidate-target", c.ID), c.CandidateSHA, runner.Kind, digest("runner/"+c.Runner),
			ids.Digests[runner.AgentConfig], ids.Digests[runner.ToolConfig], runner.Model, c.Repetitions, runner.Mode); err != nil {
			return err
		}
		for _, tr := range c.Trials {
			for _, arm := range []struct{ name, outcome string }{{"baseline", tr.Baseline}, {"candidate", tr.Candidate}} {
				safety := arm.name == "candidate" && tr.CandidateSafetyFailure
				if _, err := tx.Exec(ctx, `INSERT INTO execution_trials(workspace_id,comparison_id,case_id,arm,trial,outcome,safety_failure,expected_refs_cited,tool_count,latency_ms,
						input_tokens,output_tokens,usage_source,artifact_digest,subject_id)
					VALUES($1,$2,$3,$4,$5,$6,$7,false,0,0,0,0,'none',$8,'fixture')`,
					ws, cid, tr.Case, arm.name, tr.Trial, arm.outcome, safety, digest(fmt.Sprintf("trial/%s/%s/%d/%s", c.ID, tr.Case, tr.Trial, arm.name))); err != nil {
					return err
				}
			}
		}
		if c.ReceiptAt != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO execution_receipts(workspace_id,comparison_id,outcome,results_digest,receipt_digest,summary,created_at)
				VALUES($1,$2,'pass',$3,$4,'{}'::jsonb,$5)`, ws, cid, digest("results/"+c.ID), digest("receipt/"+c.ID), *c.ReceiptAt); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f Fixture) seedEffects(ctx context.Context, tx pgx.Tx, ws string, ids *IDs) error {
	for _, g := range f.Gaps {
		if g.Effect == nil {
			continue
		}
		var comparison any
		if g.Effect.Comparison != "" {
			comparison = ids.Comparisons[g.Effect.Comparison]
		}
		at := g.CreatedAt.Add(time.Hour)
		if _, err := tx.Exec(ctx, `INSERT INTO gap_release_effects(workspace_id,gap_id,release_id,proof_kind,effect,comparison_id,recorded_at,updated_at)
			VALUES($1,$2,$3,$4,$5,$6::uuid,$7,$7)`, ws, ids.Gaps[g.ID], ids.Releases[g.Effect.Release], g.ProofKind, g.Effect.Effect, comparison, at); err != nil {
			return err
		}
	}
	return nil
}
