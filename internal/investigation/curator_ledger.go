package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/jackc/pgx/v5"
)

// CuratorLedger is the PostgreSQL implementation of curator.Ledger. Every
// write runs through Store.DB.WithWorkspace, so the lease fence installed by
// the investigation step guards it and a worker that lost its lease cannot
// spend budget or record an action.
type CuratorLedger struct{ Store Store }

// CuratorLedger returns the ledger for this store's workspace.
func (s Store) CuratorLedger() CuratorLedger { return CuratorLedger{Store: s} }

var _ curator.Ledger = CuratorLedger{}

func (l CuratorLedger) check(ic curator.InvestigationContext) error {
	if ic.WorkspaceID != l.Store.Workspace || ic.PolicyVersion != l.Store.PolicyVersion {
		return ErrMismatch
	}
	return nil
}

const budgetCols = `max_model_calls,max_source_fetches,max_tokens,max_tool_steps,max_wall_ms,max_evidence_bytes,max_output_tokens,
    model_calls,source_fetches,tool_steps,tokens_committed,evidence_bytes,token_overage,exhausted_reason,started_at,deadline_at`

func scanBudget(row pgx.Row) (curator.BudgetState, error) {
	var st curator.BudgetState
	var wallMS int64
	l, u := &st.Limits, &st.Used
	err := row.Scan(&l.MaxModelCalls, &l.MaxSourceFetches, &l.MaxTokens, &l.MaxToolSteps, &wallMS, &l.MaxEvidenceBytes, &l.MaxOutputTokens,
		&u.ModelCalls, &u.SourceFetches, &u.ToolSteps, &u.Tokens, &u.EvidenceBytes, &u.Overage, &u.Exhausted, &st.StartedAt, &st.DeadlineAt)
	l.MaxWall = time.Duration(wallMS) * time.Millisecond
	return st, err
}

// Begin creates the budget row with the attempt's limits on first use.
func (l CuratorLedger) Begin(ctx context.Context, ic curator.InvestigationContext, now time.Time) (curator.BudgetState, error) {
	if err := l.check(ic); err != nil {
		return curator.BudgetState{}, err
	}
	b := ic.Budget.Normalize()
	var st curator.BudgetState
	err := l.Store.DB.WithWorkspace(ctx, l.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO curator_budgets(workspace_id,attempt_id,max_model_calls,max_source_fetches,max_tokens,max_tool_steps,
            max_wall_ms,max_evidence_bytes,max_output_tokens,started_at,deadline_at)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`, l.Store.Workspace, ic.AttemptID, b.MaxModelCalls, b.MaxSourceFetches,
			b.MaxTokens, b.MaxToolSteps, b.MaxWall.Milliseconds(), b.MaxEvidenceBytes, b.MaxOutputTokens, now, now.Add(b.MaxWall)); err != nil {
			return err
		}
		var err error
		st, err = scanBudget(tx.QueryRow(ctx, `SELECT `+budgetCols+` FROM curator_budgets WHERE workspace_id=$1 AND attempt_id=$2`, l.Store.Workspace, ic.AttemptID))
		return err
	})
	return st, wrap("begin curator budget", err)
}

// Reserve charges every dimension or none, under a row lock. A key that was
// already applied returns the current state without charging again.
func (l CuratorLedger) Reserve(ctx context.Context, ic curator.InvestigationContext, r curator.Reservation) (curator.BudgetState, error) {
	if err := l.check(ic); err != nil {
		return curator.BudgetState{}, err
	}
	var st curator.BudgetState
	var exhausted string
	err := l.Store.DB.WithWorkspace(ctx, l.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var keys []string
		var err error
		st, err = scanBudget(tx.QueryRow(ctx, `SELECT `+budgetCols+` FROM curator_budgets WHERE workspace_id=$1 AND attempt_id=$2 FOR UPDATE`, l.Store.Workspace, ic.AttemptID))
		if err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, `SELECT reserved_keys FROM curator_budgets WHERE workspace_id=$1 AND attempt_id=$2`, l.Store.Workspace, ic.AttemptID).Scan(&keys); err != nil {
			return err
		}
		if slices.Contains(keys, r.Key) {
			return nil
		}
		u, lim := st.Used, st.Limits
		switch {
		case u.Overage:
			exhausted = curator.ExhaustedOverage
		case !r.Now.Before(st.DeadlineAt):
			exhausted = curator.ExhaustedWall
		case u.ModelCalls+r.ModelCalls > lim.MaxModelCalls:
			exhausted = curator.ExhaustedModelCalls
		case u.SourceFetches+r.SourceFetches > lim.MaxSourceFetches:
			exhausted = curator.ExhaustedSourceFetches
		case u.ToolSteps+r.ToolSteps > lim.MaxToolSteps:
			exhausted = curator.ExhaustedToolSteps
		case u.Tokens+r.Tokens > int64(lim.MaxTokens):
			exhausted = curator.ExhaustedTokens
		case u.EvidenceBytes+r.EvidenceBytes > int64(lim.MaxEvidenceBytes):
			exhausted = curator.ExhaustedEvidenceBytes
		}
		if exhausted != "" {
			_, err = tx.Exec(ctx, `UPDATE curator_budgets SET exhausted_reason=CASE WHEN exhausted_reason='' THEN $3 ELSE exhausted_reason END,updated_at=now()
                WHERE workspace_id=$1 AND attempt_id=$2`, l.Store.Workspace, ic.AttemptID, exhausted)
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE curator_budgets SET model_calls=model_calls+$3,source_fetches=source_fetches+$4,tool_steps=tool_steps+$5,
            tokens_committed=tokens_committed+$6,evidence_bytes=evidence_bytes+$7,reserved_keys=array_append(reserved_keys,$8),updated_at=now()
            WHERE workspace_id=$1 AND attempt_id=$2`, l.Store.Workspace, ic.AttemptID, r.ModelCalls, r.SourceFetches, r.ToolSteps, r.Tokens, r.EvidenceBytes, r.Key); err != nil {
			return err
		}
		st, err = scanBudget(tx.QueryRow(ctx, `SELECT `+budgetCols+` FROM curator_budgets WHERE workspace_id=$1 AND attempt_id=$2`, l.Store.Workspace, ic.AttemptID))
		return err
	})
	if err == nil && exhausted != "" {
		return st, &curator.ExhaustedError{Reason: exhausted}
	}
	return st, wrap("reserve curator budget", err)
}

// Settle reconciles reserved tokens with the provider's count, once per key.
func (l CuratorLedger) Settle(ctx context.Context, ic curator.InvestigationContext, s curator.Settlement) (curator.BudgetState, error) {
	if err := l.check(ic); err != nil {
		return curator.BudgetState{}, err
	}
	var st curator.BudgetState
	err := l.Store.DB.WithWorkspace(ctx, l.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var keys []string
		if err := tx.QueryRow(ctx, `SELECT reserved_keys FROM curator_budgets WHERE workspace_id=$1 AND attempt_id=$2 FOR UPDATE`,
			l.Store.Workspace, ic.AttemptID).Scan(&keys); err != nil {
			return err
		}
		key := "settle:" + s.Key
		if !slices.Contains(keys, key) {
			if _, err := tx.Exec(ctx, `UPDATE curator_budgets SET tokens_committed=GREATEST(0,tokens_committed+$3),token_overage=token_overage OR $4,
                reserved_keys=array_append(reserved_keys,$5),updated_at=now() WHERE workspace_id=$1 AND attempt_id=$2`,
				l.Store.Workspace, ic.AttemptID, s.TokenDelta, s.Overage, key); err != nil {
				return err
			}
		}
		var err error
		st, err = scanBudget(tx.QueryRow(ctx, `SELECT `+budgetCols+` FROM curator_budgets WHERE workspace_id=$1 AND attempt_id=$2`, l.Store.Workspace, ic.AttemptID))
		return err
	})
	return st, wrap("settle curator budget", err)
}

// clipText truncates to at most n bytes on a rune boundary, so the result is
// always valid UTF-8 and cannot fail a text column insert.
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Append records one action. It is idempotent on (step, kind, try).
func (l CuratorLedger) Append(ctx context.Context, ic curator.InvestigationContext, a curator.Action) error {
	if err := l.check(ic); err != nil {
		return err
	}
	if len(a.Payload) > 0 && (len(a.Payload) > 48<<10 || policy.Redact(string(a.Payload)) != string(a.Payload)) {
		return ErrMismatch
	}
	ids := a.EvidenceIDs
	if len(ids) > 100 {
		ids = ids[:100]
	}
	if ids == nil {
		ids = []string{}
	}
	return wrap("append curator action", l.Store.DB.WithWorkspace(ctx, l.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO curator_actions(workspace_id,attempt_id,seq,step,try,kind,name,input_digest,output_digest,evidence_ids,
            duration_ms,input_tokens,output_tokens,outcome,reason) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) ON CONFLICT DO NOTHING`,
			l.Store.Workspace, ic.AttemptID, a.Seq, a.Step, a.Try, a.Kind, clipText(a.Name, 64), a.InputDigest, a.OutputDigest, ids,
			a.DurationMS, a.InputTokens, a.OutputTokens, a.Outcome, clipText(a.Reason, 80))
		if err != nil || tag.RowsAffected() != 1 || len(a.Payload) == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO curator_payloads(workspace_id,attempt_id,seq,payload,expires_at)
            SELECT $1,$2,$3,$4,now()+make_interval(days=>w.retention_days) FROM workspaces w WHERE w.id=$1`,
			l.Store.Workspace, ic.AttemptID, a.Seq, a.Payload)
		return err
	}))
}

// Actions returns the attempt's rows in order, with replay payloads.
func (l CuratorLedger) Actions(ctx context.Context, ic curator.InvestigationContext) ([]curator.Action, error) {
	if err := l.check(ic); err != nil {
		return nil, err
	}
	var out []curator.Action
	err := l.Store.DB.WithWorkspace(ctx, l.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT a.seq,a.step,a.try,a.kind,a.name,a.input_digest,a.output_digest,a.evidence_ids,a.duration_ms,a.input_tokens,
            a.output_tokens,a.outcome,a.reason,p.payload FROM curator_actions a LEFT JOIN curator_payloads p
            ON (p.workspace_id,p.attempt_id,p.seq)=(a.workspace_id,a.attempt_id,a.seq)
            WHERE a.workspace_id=$1 AND a.attempt_id=$2 ORDER BY a.seq`, l.Store.Workspace, ic.AttemptID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a curator.Action
			var payload []byte
			if err := rows.Scan(&a.Seq, &a.Step, &a.Try, &a.Kind, &a.Name, &a.InputDigest, &a.OutputDigest, &a.EvidenceIDs, &a.DurationMS,
				&a.InputTokens, &a.OutputTokens, &a.Outcome, &a.Reason, &payload); err != nil {
				return err
			}
			a.Payload = payload
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, wrap("list curator actions", err)
}

// Decision returns the stored final decision, if one was recorded.
func (l CuratorLedger) Decision(ctx context.Context, ic curator.InvestigationContext) (curator.ProposalDecision, bool, error) {
	var d curator.ProposalDecision
	if err := l.check(ic); err != nil {
		return d, false, err
	}
	var raw []byte
	err := l.Store.DB.WithWorkspace(ctx, l.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT body FROM curator_decisions WHERE workspace_id=$1 AND attempt_id=$2`, l.Store.Workspace, ic.AttemptID).Scan(&raw)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return d, false, nil
	}
	if err != nil {
		return d, false, fmt.Errorf("read curator decision: %w", err)
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return d, false, fmt.Errorf("decode curator decision: %w", err)
	}
	return d, true, nil
}

// SaveDecision records the decision once and appends a content-free audit
// event. A second save of the same attempt is a no-op.
func (l CuratorLedger) SaveDecision(ctx context.Context, ic curator.InvestigationContext, d curator.ProposalDecision) error {
	if err := l.check(ic); err != nil {
		return err
	}
	body, err := json.Marshal(d)
	if err != nil {
		return fmt.Errorf("encode curator decision: %w", err)
	}
	if len(body) > 256<<10 || policy.Redact(string(body)) != string(body) {
		return ErrMismatch
	}
	// cannot fail: d marshalled above, and these are plain parts of it.
	claims, _ := json.Marshal(nonNil(d.Claims))
	ops, _ := json.Marshal(nonNil(d.Operations))
	intent, _ := json.Marshal(d.EvaluationIntent)
	use, _ := json.Marshal(d.Budget)
	ack := len(curator.AckSentences(d.Claims))
	return wrap("save curator decision", l.Store.DB.WithWorkspace(ctx, l.Store.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO curator_decisions(workspace_id,attempt_id,gap_id,schema_version,decision,method,abstain_reason,reason_detail,
            risk_level,base_sha,base_tree_digest,prompt_version,model_name,summary,uncertainty,ack_required,claims,operations,affected_uris,
            experience_ids,feedback_ids,evaluation_intent,budget_use,decision_digest,body)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25) ON CONFLICT DO NOTHING`,
			l.Store.Workspace, ic.AttemptID, ic.GapID, curator.SchemaVersion, d.Decision, d.Method, clipText(d.AbstainReason, 48), clipText(d.ReasonDetail, 120),
			d.Risk, d.BaseSHA, d.BaseTreeDigest, clipText(d.PromptVersion, 40), clipText(d.Model, 120), clipText(d.Summary, 1200), clipText(d.Uncertainty, 400),
			ack, claims, ops, nonNil(d.AffectedURIs), nonNil(d.ExperienceIDs), nonNil(d.FeedbackIDs), intent, use, d.Digest(), body)
		if err != nil || tag.RowsAffected() != 1 {
			return err
		}
		_, err = audit.Append(ctx, tx, l.Store.Workspace, audit.Event{Actor: "curator", Action: "curator-decision", ObjectType: "attempt", ObjectID: ic.AttemptID,
			Details: map[string]any{"decision": d.Decision, "method": d.Method, "reason": d.AbstainReason, "detail": clipText(d.ReasonDetail, 60),
				"model_calls": d.Budget.ModelCalls, "tool_steps": d.Budget.ToolSteps, "source_fetches": d.Budget.SourceFetches, "digest": d.Digest()}})
		return err
	}))
}

func nonNil[T any](in []T) []T {
	if in == nil {
		return []T{}
	}
	return in
}
