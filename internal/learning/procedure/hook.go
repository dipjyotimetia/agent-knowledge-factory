package procedure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/jackc/pgx/v5"
)

// GapActor is the identity that audits procedure candidate decisions.
const GapActor = "procedure-mining"

// Hook connects procedure mining to the shared scanner. It stores one link per
// proof-bearing run, keeps the procedure view of each candidate, and decides
// eligibility from the links: distinct runs with distinct proof references,
// inside the window, with no unresolved counterexample. The shared candidate,
// checkpoint, quota and outbox stay the ones every kind uses.
type Hook struct {
	Policy  Policy
	Catalog SkillCatalog
}

var _ discovery.Hook = Hook{}

// Observe implements discovery.Hook. It returns an Observation for a run that
// counts, and for an excluded run that reported tool calls (so the exclusion is
// counted). A run with no tool calls is not a procedure and returns nil.
func (h Hook) Observe(run learning.Run) any {
	obs := Reduce(h.Policy, run)
	if obs.Role == RoleNone && (obs.Excluded == "" || !obs.HadTools) {
		return nil
	}
	return obs
}

// Persist implements discovery.Hook.
func (h Hook) Persist(ctx context.Context, tx pgx.Tx, workspace string, v any, now time.Time) (discovery.HookResult, error) {
	obs, ok := v.(Observation)
	if !ok {
		return discovery.HookResult{}, errorf("procedure hook received %T", v)
	}
	if obs.Role == RoleNone {
		return discovery.HookResult{Counters: map[string]int64{"procedure_excluded_" + string(obs.Excluded): 1}}, nil
	}
	role := obs.Role
	if role == RoleSuccess {
		// One proof reference supports one run. A second run that reuses it adds
		// no support: it is stored, and it never counts.
		var other string
		err := tx.QueryRow(ctx, `SELECT run_id FROM procedure_run_links WHERE workspace_id=$1 AND signature=$2 AND proof_id=$3
			AND role='success' AND run_id<>$4 LIMIT 1`, workspace, obs.Signature, obs.OutcomeProofID, obs.RunID).Scan(&other)
		switch {
		case err == nil:
			role = RoleDuplicateProof
		case !errors.Is(err, pgx.ErrNoRows):
			return discovery.HookResult{}, err
		}
	}
	steps, err := json.Marshal(obs.Steps)
	if err != nil {
		return discovery.HookResult{}, fmt.Errorf("marshal procedure steps: %w", err)
	}
	entities := obs.Entities
	if entities == nil {
		entities = []string{}
	}
	var duration *int64
	if obs.Duration > 0 {
		ms := obs.Duration.Milliseconds()
		duration = &ms
	}
	counterKind := ""
	if role == RoleCounterexample {
		counterKind = obs.CounterKind
	}
	if _, err := tx.Exec(ctx, `INSERT INTO procedure_run_links(workspace_id,signature,run_id,role,counter_kind,actor_id,proof_id,event_id,task_kind,scope,
			entities,release,agent_version,duration_ms,steps,observed_at,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
		ON CONFLICT (workspace_id,signature,run_id) DO UPDATE SET
			role = CASE WHEN EXCLUDED.role='counterexample' THEN 'counterexample' ELSE procedure_run_links.role END,
			counter_kind = CASE WHEN EXCLUDED.role='counterexample' THEN EXCLUDED.counter_kind ELSE procedure_run_links.counter_kind END`,
		workspace, obs.Signature, obs.RunID, string(role), counterKind, obs.ActorID, obs.OutcomeProofID, obs.EventID, obs.TaskKind, obs.Scope,
		entities, obs.ReleaseID, obs.AgentVersion, duration, steps, obs.ObservedAt, now); err != nil {
		return discovery.HookResult{}, fmt.Errorf("store procedure run link: %w", err)
	}
	counters := map[string]int64{}
	if role == RoleDuplicateProof {
		counters["procedure_duplicate_proof"] = 1
	}
	// Other patterns of the same task and scope are competitors of this one, so
	// their view changes too.
	sigs := []string{obs.Signature}
	rows, err := tx.Query(ctx, `SELECT DISTINCT signature FROM procedure_run_links WHERE workspace_id=$1 AND task_kind=$2 AND scope=$3
		AND signature<>$4 AND role='success' ORDER BY signature LIMIT 20`, workspace, obs.TaskKind, obs.Scope, obs.Signature)
	if err != nil {
		return discovery.HookResult{}, fmt.Errorf("read competing procedures: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sig string
		if err := rows.Scan(&sig); err != nil {
			return discovery.HookResult{}, err
		}
		sigs = append(sigs, sig)
	}
	if err := rows.Err(); err != nil {
		return discovery.HookResult{}, err
	}
	return discovery.HookResult{Counters: counters, Signatures: sigs}, nil
}

type linkSummary struct {
	support, actors, counter int
	task, scope              string
	entities                 []string
	steps                    []byte
	first, last              time.Time
}

// Gate implements discovery.Hook. Eligibility here is computed from the links,
// not from the shared signal count, because the shared count cannot see a proof
// reference reused by two runs or a counterexample.
func (h Hook) Gate(ctx context.Context, tx pgx.Tx, in discovery.GateInput) (learning.Evaluation, error) {
	since := in.Now.Add(-in.Window)
	var sum linkSummary
	err := tx.QueryRow(ctx, `SELECT count(*), count(DISTINCT actor_id), coalesce(min(observed_at), $3), coalesce(max(observed_at), $3)
		FROM procedure_run_links WHERE workspace_id=$1 AND signature=$2 AND role='success' AND observed_at >= $3`,
		in.Workspace, in.Group.Signature, since).Scan(&sum.support, &sum.actors, &sum.first, &sum.last)
	if err != nil {
		return in.Eval, fmt.Errorf("summarise procedure runs: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM procedure_run_links WHERE workspace_id=$1 AND signature=$2 AND role='counterexample'
		AND resolved_at IS NULL AND observed_at >= $3`, in.Workspace, in.Group.Signature, since).Scan(&sum.counter); err != nil {
		return in.Eval, fmt.Errorf("count counterexamples: %w", err)
	}
	if sum.support > 0 {
		err = tx.QueryRow(ctx, `SELECT task_kind, scope, entities, steps FROM procedure_run_links WHERE workspace_id=$1 AND signature=$2
			AND role='success' ORDER BY observed_at DESC, run_id LIMIT 1`, in.Workspace, in.Group.Signature).Scan(&sum.task, &sum.scope, &sum.entities, &sum.steps)
		if err != nil {
			return in.Eval, err
		}
	}
	var competing int
	if sum.support > 0 {
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT signature) FROM procedure_run_links WHERE workspace_id=$1 AND role='success'
			AND task_kind=$2 AND scope=$3 AND signature<>$4 AND observed_at >= $5`, in.Workspace, sum.task, sum.scope, in.Group.Signature, since).Scan(&competing); err != nil {
			return in.Eval, err
		}
	}
	ev := in.Eval
	ev.DistinctRuns, ev.DistinctActors = sum.support, sum.actors
	ev.Score = learning.Score(sum.support, in.Group.Severity, 0)
	met := sum.support >= in.Threshold
	conflict := met && sum.counter > 0
	ev.Eligible = met && sum.counter == 0
	reasons := map[string]struct{}{}
	for _, r := range ev.Reasons {
		switch r {
		case string(learning.ReasonThresholdMet), string(learning.ReasonBelowThreshold), string(learning.ReasonFewActors):
		default:
			reasons[r] = struct{}{}
		}
	}
	switch {
	case ev.Eligible:
		reasons[string(learning.ReasonThresholdMet)] = struct{}{}
	case !met:
		reasons[string(learning.ReasonBelowThreshold)] = struct{}{}
		if in.Eval.DistinctRuns >= in.Threshold {
			// The shared count met the threshold, the proof references did not.
			reasons[string(learning.ReasonProofDuplicate)] = struct{}{}
		}
	}
	if sum.counter > 0 {
		reasons[string(learning.ReasonCounterexample)] = struct{}{}
	}
	if conflict {
		reasons[string(learning.ReasonProcedureConflict)] = struct{}{}
	}
	ev.Reasons = ev.Reasons[:0]
	for r := range reasons {
		ev.Reasons = append(ev.Reasons, r)
	}
	slices.Sort(ev.Reasons)
	if sum.support == 0 {
		return ev, nil
	}
	if err := h.record(ctx, tx, in, sum, competing, conflict, ev.Eligible); err != nil {
		return ev, err
	}
	return ev, nil
}

// record upserts the procedure view of a candidate and audits an escalation
// once.
func (h Hook) record(ctx context.Context, tx pgx.Tx, in discovery.GateInput, sum linkSummary, competing int, conflict, eligible bool) error {
	lower := wilsonLowerPct(sum.support, sum.support+sum.counter)
	if _, err := tx.Exec(ctx, `INSERT INTO procedure_candidates(workspace_id,candidate_id,signature,task_kind,scope,entities,steps,support_runs,distinct_actors,
			counterexamples,competing,success_lower_pct,escalated,escalated_at,first_run_at,last_run_at,created_at,updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,CASE WHEN $13 THEN $14::timestamptz END,$15,$16,$14,$14)
		ON CONFLICT (workspace_id,candidate_id) DO UPDATE SET steps=EXCLUDED.steps,entities=EXCLUDED.entities,support_runs=EXCLUDED.support_runs,
			distinct_actors=EXCLUDED.distinct_actors,counterexamples=EXCLUDED.counterexamples,competing=EXCLUDED.competing,
			success_lower_pct=EXCLUDED.success_lower_pct,escalated=EXCLUDED.escalated,
			escalated_at=CASE WHEN EXCLUDED.escalated AND procedure_candidates.escalated_at IS NULL THEN $14 ELSE procedure_candidates.escalated_at END,
			first_run_at=EXCLUDED.first_run_at,last_run_at=EXCLUDED.last_run_at,updated_at=$14`,
		in.Workspace, in.CandidateID, in.Group.Signature, sum.task, sum.scope, sum.entities, sum.steps, sum.support, sum.actors,
		sum.counter, competing, lower, conflict, in.Now.UTC(), sum.first.UTC(), sum.last.UTC()); err != nil {
		return fmt.Errorf("record procedure candidate: %w", err)
	}
	if conflict {
		var announced bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM audit_events WHERE workspace_id=$1 AND action='procedure-conflict-escalated' AND object_id=$2)`,
			in.Workspace, in.CandidateID).Scan(&announced); err != nil {
			return err
		}
		if !announced {
			if _, err := audit.Append(ctx, tx, in.Workspace, audit.Event{
				Actor: GapActor, Action: "procedure-conflict-escalated", ObjectType: "learning_candidate", ObjectID: in.CandidateID,
				Details: map[string]any{"support_runs": sum.support, "counterexamples": sum.counter},
			}); err != nil {
				return err
			}
		}
	}
	if eligible && h.Catalog != nil {
		return h.refreshOverlap(ctx, tx, in.Workspace, in.CandidateID, sum.task, sum.steps)
	}
	return nil
}

// Detail implements discovery.Hook.
func (h Hook) Detail(ctx context.Context, tx pgx.Tx, workspace, candidateID string) (any, error) {
	d, err := loadDetail(ctx, tx, workspace, candidateID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("procedure detail: %w", err)
	}
	return d, nil
}

// Maintain implements discovery.Hook. Run links expire under the workspace
// retention. The counts on the candidate and the receipt stay.
func (h Hook) Maintain(ctx context.Context, tx pgx.Tx, workspace string, now time.Time) error {
	_, err := tx.Exec(ctx, `DELETE FROM procedure_run_links l USING workspaces w WHERE w.id=l.workspace_id AND l.workspace_id=$1
		AND l.observed_at < $2::timestamptz - make_interval(days => w.retention_days)`, workspace, now.UTC())
	if err != nil {
		return fmt.Errorf("expire procedure run links: %w", err)
	}
	return nil
}
