package publication

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type switchPlan struct {
	releaseID, sha, candidateID, treeDigest string
	installed                               time.Time
}

func (c *Control) read(ctx context.Context) (workspaceState, error) {
	var st workspaceState
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		st, err = scanState(ctx, tx, c.svc.Workspace, workspaceStateQuery)
		return err
	})
	return st, wrapOp("read workspace state", err)
}

// prepareTarget selects a previously installed release for sha and revalidates
// it against the current policy. The release must have a passing receipt and
// no open quarantine. Its tree is read from the exact Git SHA and must match
// the digest recorded at install time. The private index is retained for the
// pointer switch. Nothing here changes the active pointer.
func (c *Control) prepareTarget(ctx context.Context, sha string, generation int64, pending []quarantineRecord) (switchPlan, error) {
	plan := switchPlan{sha: sha}
	for _, q := range pending {
		if q.sha == sha {
			return plan, &TargetError{Code: "quarantined"}
		}
	}
	var outcome string
	var quarantined, sameRepository, pruned bool
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT l.id::text,l.tree_digest,l.installed_at,r.outcome,
            EXISTS(SELECT 1 FROM release_quarantines q WHERE q.workspace_id=l.workspace_id AND q.git_sha=l.git_sha AND q.cleared_at IS NULL),
            lower(l.repository)=lower($3), l.pruned_at IS NOT NULL
            FROM knowledge_releases l JOIN publication_receipts r ON (r.workspace_id,r.candidate_id)=(l.workspace_id,l.receipt_id)
            WHERE l.workspace_id=$1 AND l.git_sha=$2
            ORDER BY (r.outcome='passed') DESC,(l.pruned_at IS NULL) DESC,l.installed_at DESC LIMIT 1`, c.svc.Workspace, sha, c.svc.Identity.Repository).
			Scan(&plan.releaseID, &plan.treeDigest, &plan.installed, &outcome, &quarantined, &sameRepository, &pruned)
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return plan, &TargetError{Code: "unknown-release"}
	case err != nil:
		return plan, err
	case !sameRepository:
		return plan, &TargetError{Code: "unknown-release"}
	case quarantined:
		return plan, &TargetError{Code: "quarantined"}
	case pruned:
		return plan, &TargetError{Code: prunedCode}
	case outcome != "passed":
		return plan, &TargetError{Code: "invalid-receipt"}
	}
	files, err := c.svc.Forge.Tree(ctx, sha)
	if err != nil {
		return plan, &TargetError{Code: "unverifiable", Cause: err}
	}
	if digest := publish.TreeDigest(files); digest != plan.treeDigest {
		return plan, &TargetError{Code: "tree-mismatch"}
	}
	// A rollback target must still be part of the default branch's history.
	head, err := c.svc.head(ctx)
	if err != nil {
		return plan, &TargetError{Code: "unverifiable", Cause: err}
	}
	ancestor, err := c.svc.Forge.IsAncestor(ctx, sha, head)
	if err != nil {
		return plan, &TargetError{Code: "unverifiable", Cause: err}
	}
	if !ancestor {
		return plan, &TargetError{Code: "history-diverged"}
	}
	base := Baseline{SHA: sha, ReleaseID: plan.releaseID, Generation: generation}
	receipt, err := c.svc.evaluate(ctx, operation{retain: true, trigger: "rollback", pending: pending}, "", base, sha, files)
	if errors.Is(err, ErrRejected) {
		return plan, &TargetError{Code: "revalidation-" + receipt.Reason, Cause: err}
	}
	if err != nil {
		return plan, err
	}
	plan.candidateID = receipt.CandidateID
	if err := c.preflightSwitch(ctx, plan); err != nil {
		c.svc.dropCandidate(ctx, plan.candidateID)
		return plan, err
	}
	return plan, nil
}

// errPreflightDone rolls back the preflight transaction once its checks pass.
var errPreflightDone = errors.New("publication: preflight complete")

// preflightSwitch runs the refusals that switchTx applies to a staged target,
// withdrawn items and revoked sources, in a transaction that is always rolled
// back. findSafe then skips a target that switchTx would refuse instead of
// choosing it and failing the whole operation. switchTx repeats both checks
// under the workspace lock, so this is advisory, never the gate.
func (c *Control) preflightSwitch(ctx context.Context, plan switchPlan) error {
	var refused error
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if c.svc.EnforceSources {
			if err := c.svc.linkRelease(ctx, tx, plan.releaseID, candidateKey(plan.candidateID)); err != nil {
				if !errors.Is(err, ErrRejected) {
					return err
				}
				refused = &TargetError{Code: "source-revoked", Cause: err}
				return errPreflightDone
			}
		}
		withdrawn, err := governance.WithdrawnInTx(ctx, tx, c.svc.Workspace, candidateKey(plan.candidateID))
		if err != nil {
			return err
		}
		if len(withdrawn) > 0 {
			refused = &TargetError{Code: "withdrawn"}
		}
		return errPreflightDone
	})
	if errors.Is(err, errPreflightDone) {
		return refused
	}
	return err
}

// findSafe revalidates candidate releases in order of preference and returns
// the first that is still safe to serve. last-safe comes first. A candidate
// refused with a TargetError is skipped. ok is false with a nil error only when
// every candidate was refused or none exists. A failure to list candidates, or
// an infrastructure error on a candidate when none passed, is returned so the
// caller does not mistake it for "no safe release".
func (c *Control) findSafe(ctx context.Context, exclude []string, generation int64, lastSafe string, pending []quarantineRecord) (switchPlan, bool, error) {
	var shas []string
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT l.git_sha FROM knowledge_releases l
            JOIN publication_receipts r ON (r.workspace_id,r.candidate_id)=(l.workspace_id,l.receipt_id)
            WHERE l.workspace_id=$1 AND r.outcome='passed' AND l.git_sha<>ALL($2::text[]) AND lower(l.repository)=lower($3)
            AND l.git_sha ~ '^[a-f0-9]{40}$' AND l.pruned_at IS NULL
            AND NOT EXISTS (SELECT 1 FROM release_quarantines q WHERE q.workspace_id=l.workspace_id AND q.git_sha=l.git_sha AND q.cleared_at IS NULL)
            GROUP BY l.git_sha ORDER BY bool_or(l.id::text=$4) DESC,max(l.installed_at) DESC LIMIT 5`,
			c.svc.Workspace, exclude, c.svc.Identity.Repository, lastSafe)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sha string
			if err := rows.Scan(&sha); err != nil {
				return err
			}
			shas = append(shas, sha)
		}
		return rows.Err()
	})
	if err != nil {
		return switchPlan{}, false, fmt.Errorf("list rollback candidates: %w", err)
	}
	var failures []error
	for _, sha := range shas {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		plan, err := c.prepareTarget(ctx, sha, generation, pending)
		if err == nil {
			return plan, true, nil
		}
		if _, ok := errors.AsType[*TargetError](err); !ok {
			failures = append(failures, fmt.Errorf("revalidate %s: %w", sha, err))
		}
	}
	return switchPlan{}, false, errors.Join(failures...)
}

// switchTx installs a revalidated private index and points the workspace at
// it while keeping the workspace held. The previous release's rows stay,
// marked superseded. The caller holds the workspace row lock.
func (c *Control) switchTx(ctx context.Context, tx pgx.Tx, st workspaceState, plan switchPlan, reason string) (int64, error) {
	var staged, quarantined bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM publication_candidates WHERE workspace_id=$1 AND id=$2 AND tree_digest=$3
        AND expires_at>clock_timestamp()),
        EXISTS(SELECT 1 FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$4 AND cleared_at IS NULL)`,
		c.svc.Workspace, plan.candidateID, plan.treeDigest, plan.sha).Scan(&staged, &quarantined); err != nil {
		return 0, err
	}
	if quarantined {
		return 0, &TargetError{Code: "quarantined"}
	}
	if !staged {
		return 0, ErrStale
	}
	// Retention takes the workspace row lock before it prunes, so a prune that
	// committed after prepareTarget is seen here.
	if pruned, err := releasePrunedTx(ctx, tx, c.svc.Workspace, plan.releaseID); err != nil {
		return 0, err
	} else if pruned {
		return 0, &TargetError{Code: prunedCode}
	}
	if c.svc.EnforceSources {
		if err := c.svc.linkRelease(ctx, tx, plan.releaseID, candidateKey(plan.candidateID)); err != nil {
			// Only a source decision refuses the target. A database error is
			// returned as is, so a quarantine retries instead of failing closed.
			if !errors.Is(err, ErrRejected) {
				return 0, err
			}
			return 0, &TargetError{Code: "source-revoked", Cause: err}
		}
	}
	// A withdrawal is not undone by a rollback: a target that carries a
	// withdrawn item is refused, as one that cites a revoked source is.
	withdrawn, err := governance.WithdrawnInTx(ctx, tx, c.svc.Workspace, candidateKey(plan.candidateID))
	if err != nil {
		return 0, err
	}
	if len(withdrawn) > 0 {
		return 0, &TargetError{Code: "withdrawn"}
	}
	if err := installIndex(ctx, tx, c.svc.Workspace, plan.candidateID, st.sha, plan.sha); err != nil {
		return 0, err
	}
	var generation int64
	err = tx.QueryRow(ctx, `UPDATE workspaces SET published_sha=$2,active_release_id=$3,active_publication_receipt_id=$4,last_safe_release_id=$3,
        retrieval_unavailable=false,publication_hold=true,hold_reason_code=$5,hold_actor=$6,held_at=coalesce(held_at,now()),
        publication_generation=publication_generation+1 WHERE id=$1 RETURNING publication_generation`,
		c.svc.Workspace, plan.sha, plan.releaseID, plan.candidateID, reason, c.operator.id).Scan(&generation)
	return generation, err
}

// trySwitchTx runs switchTx in a savepoint. A target refused under the lock
// (TargetError or ErrStale) rolls back only the savepoint and reports
// switched=false so the caller can fail closed in the same transaction. Any
// other error is returned.
func (c *Control) trySwitchTx(ctx context.Context, tx pgx.Tx, st workspaceState, plan switchPlan, reason string) (bool, int64, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, 0, err
	}
	after, err := c.switchTx(ctx, sp, st, plan, reason)
	var target *TargetError
	if err != nil {
		if rbErr := sp.Rollback(ctx); rbErr != nil {
			return false, 0, rbErr
		}
		if errors.As(err, &target) || errors.Is(err, ErrStale) {
			return false, 0, nil
		}
		return false, 0, err
	}
	if err := sp.Commit(ctx); err != nil {
		return false, 0, err
	}
	return true, after, nil
}

// withdrawEffectsTx marks proof for releases that are no longer being served.
// It never changes a gap's lifecycle state. It returns the gaps that lost
// current proof so a confirmed regression can open linked recurrence gaps.
func (c *Control) withdrawEffectsTx(ctx context.Context, tx pgx.Tx, effect, reason, eventID, where string, args ...any) ([]string, error) {
	// Only current proof becomes inactive. An invalidated proof is never downgraded.
	from := "effect='effective'"
	if effect == "invalidated" {
		from = "effect<>'invalidated'"
	}
	query := `UPDATE gap_release_effects SET effect=$2,reason_code=$3,control_event_id=$4::uuid,updated_at=now()
        WHERE workspace_id=$1 AND ` + from + ` AND ` + where + ` RETURNING gap_id::text`
	rows, err := tx.Query(ctx, query, append([]any{c.svc.Workspace, effect, reason, eventID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var gaps []string
	for rows.Next() {
		var gap string
		if err := rows.Scan(&gap); err != nil {
			return nil, err
		}
		gaps = append(gaps, gap)
	}
	return gaps, rows.Err()
}

// servedEffectsTx aligns proof with the release now served after a pointer
// switch to plan. Proof for releases installed after the target is no longer
// served and becomes inactive. Proof that an earlier switch made inactive for
// the target or a release installed before it describes the served lineage
// again and becomes effective, so a rollback that moves forward (R1 back to
// R2) restores R2's proof. Invalidated proof is never restored.
func (c *Control) servedEffectsTx(ctx context.Context, tx pgx.Tx, plan switchPlan, reason, eventID string) ([]string, error) {
	gaps, err := c.withdrawEffectsTx(ctx, tx, "inactive", reason, eventID,
		`release_id IN (SELECT id FROM knowledge_releases WHERE workspace_id=$1 AND installed_at > $5)`, plan.installed)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE gap_release_effects SET effect='effective',reason_code=$2,control_event_id=$3::uuid,updated_at=now()
        WHERE workspace_id=$1 AND effect='inactive'
        AND release_id IN (SELECT id FROM knowledge_releases WHERE workspace_id=$1 AND installed_at <= $4)`,
		c.svc.Workspace, reason, eventID, plan.installed)
	return gaps, err
}

// openRecurrencesTx links a new gap to each verified gap whose proof was lost
// to a confirmed regression. The original gap keeps its historical state.
func (c *Control) openRecurrencesTx(ctx context.Context, tx pgx.Tx, gaps []string, eventID string) error {
	seen := map[string]bool{}
	for _, gap := range gaps {
		if seen[gap] {
			continue
		}
		seen[gap] = true
		id := uuid.NewString()
		tag, err := tx.Exec(ctx, `INSERT INTO gap_reports(id,workspace_id,agent_id,task_kind,category,summary,observed,expected,knowledge_refs,
            client_event_id,reported_severity,state,dedupe_signature,failure_signature,source_revision,recurrence_of)
            SELECT $3::uuid,workspace_id,'publication-control',task_kind,category,summary,observed,expected,knowledge_refs,
            'recurrence:'||$4||':'||id::text,reported_severity,'new',dedupe_signature,failure_signature,'',id
            FROM gap_reports WHERE workspace_id=$1 AND id=$2::uuid AND state='verified' ON CONFLICT DO NOTHING`, c.svc.Workspace, gap, id, eventID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO gap_events(id,workspace_id,gap_id,from_state,to_state,actor,reason,correlation_id)
            VALUES ($1,$2,$3,NULL,'new','publication-control','release regression confirmed',$4)`, uuid.NewString(), c.svc.Workspace, id, eventID); err != nil {
			return err
		}
	}
	return nil
}

// Rollback holds publication, revalidates a previously installed release under
// the current trust policy and atomically points the workspace at it. The
// workspace stays held afterwards. Git is never changed. If validation fails,
// the hold taken for the rollback remains and the active pointer is unchanged.
func (c *Control) Rollback(ctx context.Context, req ControlRequest) (ControlResult, error) {
	if err := c.authorize(ctx); err != nil {
		return ControlResult{}, err
	}
	if err := validateReason(req.Reason, req.Note); err != nil {
		return ControlResult{}, err
	}
	if err := validateSHA(req.SHA); err != nil {
		return ControlResult{}, err
	}
	if err := needGeneration(req); err != nil {
		return ControlResult{}, err
	}
	expected := *req.ExpectedGeneration
	flags := []string{}
	if req.QuarantinePrevious {
		flags = append(flags, "quarantine-previous")
	}
	digest := c.requestDigest("rollback", expected, req.SHA, req.Reason, req.Note, flags...)
	if res, ok, err := c.lookup(ctx, digest); err != nil || ok {
		return res, err
	}
	// The hold is the first atomic step. A promotion paused before its
	// compare-and-swap observes it and is rejected.
	var before workspaceState
	var held int64
	var replay ControlResult
	var replayed bool
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		st, err := c.lock(ctx, tx)
		if err != nil {
			return err
		}
		if err = c.requireRole(ctx, tx); err != nil {
			return err
		}
		if replay, replayed, err = c.replayed(ctx, tx, digest); err != nil || replayed {
			return err
		}
		if st.generation != expected {
			return ErrGeneration
		}
		before, held = st, st.generation
		if st.held {
			return nil
		}
		held, err = c.holdTx(ctx, tx, req.Reason)
		if err != nil {
			return err
		}
		return c.record(ctx, tx, c.operator.id, controlEvent{kind: "hold", outcome: "applied", reason: req.Reason, note: "rollback requested", sha: req.SHA,
			digest: c.requestDigest("hold", expected, req.SHA, req.Reason, req.Note, "rollback"), expected: &expected,
			before: st.generation, after: held, previousRelease: st.releaseID, previousReceipt: st.receiptID})
	})
	if err != nil || replayed {
		return replay, err
	}
	if before.sha == req.SHA {
		return ControlResult{}, &TargetError{Code: "already-active"}
	}
	var pending []quarantineRecord
	if req.QuarantinePrevious && before.sha != "" {
		// The quarantined content is what the previous release introduced
		// relative to the release installed before it, as Quarantine computes
		// it, not everything between it and the rollback target: a rollback
		// over several releases must not deny the good releases in between.
		reference, err := c.referenceSHA(ctx, before, before.sha)
		if err != nil {
			return ControlResult{}, err
		}
		if reference == "" {
			reference = req.SHA
		}
		digests, _ := c.svc.quarantineDigests(ctx, before.sha, reference)
		pending = append(pending, quarantineRecord{id: uuid.NewString(), sha: before.sha, digests: digests})
	}
	// The target is revalidated with the quarantine about to be recorded, as
	// Quarantine does: switchTx checks only quarantined commits, so a target
	// that carries the newly denied content must be refused here.
	plan, err := c.prepareTarget(ctx, req.SHA, held, pending)
	if err != nil {
		return ControlResult{}, err
	}
	var res ControlResult
	err = c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		st, err := c.lock(ctx, tx)
		if err != nil {
			return err
		}
		if st.generation != held || !st.held {
			return ErrGeneration
		}
		for _, q := range pending {
			if err = c.insertQuarantineTx(ctx, tx, q, st, req.Reason); err != nil {
				return err
			}
		}
		after, err := c.switchTx(ctx, tx, st, plan, req.Reason)
		if err != nil {
			return err
		}
		ev := controlEvent{id: uuid.NewString(), kind: "rollback", outcome: "applied", reason: req.Reason, note: req.Note, sha: req.SHA,
			digest: digest, expected: &expected, before: held, after: after, previousRelease: st.releaseID, targetRelease: plan.releaseID,
			previousReceipt: st.receiptID, targetReceipt: plan.candidateID}
		gaps, err := c.servedEffectsTx(ctx, tx, plan, req.Reason, ev.id)
		if err != nil {
			return err
		}
		for _, q := range pending {
			// The release quarantined with the rollback loses its proof the
			// same way a Quarantine of it does.
			bad, err := c.withdrawEffectsTx(ctx, tx, "invalidated", req.Reason, ev.id,
				`release_id IN (SELECT id FROM knowledge_releases WHERE workspace_id=$1 AND git_sha=$5)`, q.sha)
			if err != nil {
				return err
			}
			gaps = append(gaps, bad...)
		}
		if req.Reason == "regression-confirmed" {
			if err = c.openRecurrencesTx(ctx, tx, gaps, ev.id); err != nil {
				return err
			}
		}
		if err = c.record(ctx, tx, c.operator.id, ev); err != nil {
			return err
		}
		res = ControlResult{EventID: ev.id, Kind: "rollback", Before: held, Generation: after, ActiveSHA: plan.sha, ActiveReleaseID: plan.releaseID}
		return nil
	})
	if err != nil {
		c.svc.dropCandidate(ctx, plan.candidateID)
		return ControlResult{}, err
	}
	return res, nil
}

func (c *Control) insertQuarantineTx(ctx context.Context, tx pgx.Tx, q quarantineRecord, st workspaceState, reason string) error {
	var raw any
	if q.digests != nil {
		encoded, err := json.Marshal(q.digests)
		if err != nil {
			return err
		}
		raw = string(encoded)
	}
	_, err := tx.Exec(ctx, `INSERT INTO release_quarantines(workspace_id,id,git_sha,release_id,reason_code,invalid_digests,opened_by,opened_generation)
        VALUES ($1,$2,$3,(SELECT id FROM knowledge_releases WHERE workspace_id=$1 AND git_sha=$3 ORDER BY installed_at DESC LIMIT 1),$4,$5::jsonb,$6,$7)
        ON CONFLICT DO NOTHING`, c.svc.Workspace, q.id, q.sha, reason, raw, c.operator.id, st.generation)
	return err
}

// appliesToActive reports whether a quarantine covers the content being served.
// unknown means the forge could not answer. The caller then holds but keeps the
// pointer rather than guessing.
func (c *Control) appliesToActive(ctx context.Context, st workspaceState, pending quarantineRecord) (applies, unknown bool) {
	switch {
	case st.sha == "":
		return false, false
	case st.sha == pending.sha:
		return true, false
	case pending.digests != nil:
		files, _, err := c.svc.servedTree(ctx, Baseline{SHA: st.sha, ReleaseID: st.releaseID})
		if err != nil {
			return false, true
		}
		return containsDigests(files, pending.digests), false
	}
	descendant, err := c.svc.Forge.IsAncestor(ctx, pending.sha, st.sha)
	if err != nil {
		return false, true
	}
	return descendant, false
}

// Quarantine records a persistent denial for a commit and its invalid content.
// When the active release is affected it atomically moves to a revalidated safe
// release, or disables retrieval if none exists. Quarantined content is
// excluded from public reads in both cases.
func (c *Control) Quarantine(ctx context.Context, req ControlRequest) (ControlResult, error) {
	if err := c.authorize(ctx); err != nil {
		return ControlResult{}, err
	}
	if err := validateReason(req.Reason, req.Note); err != nil {
		return ControlResult{}, err
	}
	if err := validateSHA(req.SHA); err != nil {
		return ControlResult{}, err
	}
	if err := needGeneration(req); err != nil {
		return ControlResult{}, err
	}
	expected := *req.ExpectedGeneration
	digest := c.requestDigest("quarantine", expected, req.SHA, req.Reason, req.Note)
	if res, ok, err := c.lookup(ctx, digest); err != nil || ok {
		return res, err
	}
	st, err := c.read(ctx)
	if err != nil {
		return ControlResult{}, err
	}
	if st.generation != expected {
		return ControlResult{}, ErrGeneration
	}
	reference, err := c.referenceSHA(ctx, st, req.SHA)
	if err != nil {
		return ControlResult{}, err
	}
	// A nil digest set records the quarantine as unresolved, which denies every
	// descendant: the stricter outcome when a tree cannot be read.
	digests, _ := c.svc.quarantineDigests(ctx, req.SHA, reference)
	pending := quarantineRecord{id: uuid.NewString(), sha: req.SHA, digests: digests}
	applies, unknown := c.appliesToActive(ctx, st, pending)
	var plan switchPlan
	havePlan := false
	if applies {
		var searchErr error
		plan, havePlan, searchErr = c.findSafe(ctx, []string{req.SHA, st.sha}, expected, st.lastSafe, []quarantineRecord{pending})
		if searchErr != nil {
			// The quarantine is still recorded and, with no proven safe target,
			// retrieval is disabled below: fail closed, but say why.
			slog.WarnContext(ctx, "publication quarantine: safe release search failed; retrieval will be disabled",
				"workspace", c.svc.Workspace, "sha", req.SHA, "error", searchErr)
		}
	}
	var res ControlResult
	var failedPlan bool
	err = c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		failedPlan = false
		cur, err := c.lock(ctx, tx)
		if err != nil {
			return err
		}
		if err = c.requireRole(ctx, tx); err != nil {
			return err
		}
		if replay, ok, err := c.replayed(ctx, tx, digest); err != nil || ok {
			res = replay
			return err
		}
		if cur.generation != expected {
			return ErrGeneration
		}
		var open bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL)`,
			c.svc.Workspace, req.SHA).Scan(&open); err != nil {
			return err
		}
		if open {
			res = c.result("quarantine", cur.generation, cur, cur.generation)
			res.NoChange = true
			return nil
		}
		if err = c.insertQuarantineTx(ctx, tx, pending, cur, req.Reason); err != nil {
			return err
		}
		ev := controlEvent{id: uuid.NewString(), kind: "quarantine", outcome: "applied", reason: req.Reason, note: req.Note, sha: req.SHA,
			digest: digest, expected: &expected, before: cur.generation, previousRelease: cur.releaseID, previousReceipt: cur.receiptID}
		var after int64
		var gaps []string
		switched := false
		if applies && havePlan {
			if switched, after, err = c.trySwitchTx(ctx, tx, cur, plan, req.Reason); err != nil {
				return err
			}
			if !switched {
				// The target was refused under the lock (withdrawn, source
				// revoked or stale since findSafe). Fail closed below rather
				// than roll back the quarantine and leave the bad release served.
				failedPlan = true
			}
		}
		switch {
		case switched:
			ev.targetRelease, ev.targetReceipt = plan.releaseID, plan.candidateID
			res.ActiveSHA, res.ActiveReleaseID = plan.sha, plan.releaseID
			gaps, err = c.servedEffectsTx(ctx, tx, plan, req.Reason, ev.id)
		case applies:
			// No safe release can be proven. Fail closed: nothing is served.
			err = tx.QueryRow(ctx, `UPDATE workspaces SET published_sha='',active_release_id=NULL,active_publication_receipt_id=NULL,
                retrieval_unavailable=true,publication_hold=true,hold_reason_code=$2,hold_actor=$3,held_at=coalesce(held_at,now()),
                publication_generation=publication_generation+1 WHERE id=$1 RETURNING publication_generation`,
				c.svc.Workspace, req.Reason, c.operator.id).Scan(&after)
			res.RetrievalUnavailable = true
			if err == nil {
				gaps, err = c.withdrawEffectsTx(ctx, tx, "inactive", req.Reason, ev.id, `true`)
			}
		case unknown:
			after, err = c.holdTx(ctx, tx, req.Reason)
			res.ActiveApplicability = "unknown"
			res.ActiveSHA, res.ActiveReleaseID = cur.sha, cur.releaseID
		default:
			err = tx.QueryRow(ctx, `UPDATE workspaces SET publication_generation=publication_generation+1 WHERE id=$1
                RETURNING publication_generation`, c.svc.Workspace).Scan(&after)
			res.ActiveSHA, res.ActiveReleaseID = cur.sha, cur.releaseID
		}
		if err != nil {
			return err
		}
		invalidated, err := c.withdrawEffectsTx(ctx, tx, "invalidated", req.Reason, ev.id,
			`release_id IN (SELECT id FROM knowledge_releases WHERE workspace_id=$1 AND git_sha=$5)`, req.SHA)
		if err != nil {
			return err
		}
		if req.Reason == "regression-confirmed" {
			if err = c.openRecurrencesTx(ctx, tx, append(gaps, invalidated...), ev.id); err != nil {
				return err
			}
		}
		ev.after = after
		if err = c.record(ctx, tx, c.operator.id, ev); err != nil {
			return err
		}
		res.EventID, res.Kind, res.Before, res.Generation = ev.id, "quarantine", cur.generation, after
		return nil
	})
	if err != nil || res.NoChange || res.Replayed || failedPlan {
		if havePlan {
			c.svc.dropCandidate(ctx, plan.candidateID)
		}
	}
	return res, err
}

// referenceSHA is the commit whose tree defines "unchanged" when identifying
// the content a quarantine covers: the release installed just before the
// quarantined one, else the last safe release, else the active release.
func (c *Control) referenceSHA(ctx context.Context, st workspaceState, exclude string) (string, error) {
	var sha string
	err := c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		queries := []struct {
			sql  string
			args []any
		}{
			{`SELECT p.git_sha FROM knowledge_releases p WHERE p.workspace_id=$1 AND p.git_sha<>$2 AND p.git_sha ~ '^[a-f0-9]{40}$'
             AND p.installed_at < (SELECT max(installed_at) FROM knowledge_releases WHERE workspace_id=$1 AND git_sha=$2)
             ORDER BY p.installed_at DESC LIMIT 1`, []any{c.svc.Workspace, exclude}},
			{`SELECT git_sha FROM knowledge_releases WHERE workspace_id=$1 AND git_sha<>$2 AND id::text=$3`,
				[]any{c.svc.Workspace, exclude, st.lastSafe}},
		}
		for _, q := range queries {
			err := tx.QueryRow(ctx, q.sql, q.args...).Scan(&sha)
			if err == nil {
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("quarantine reference release: %w", err)
	}
	if sha == "" && st.sha != exclude && shaPattern.MatchString(st.sha) {
		sha = st.sha
	}
	return sha, nil
}

// ClearQuarantine revalidates the quarantined commit under the full release
// gate with that quarantine suspended, then records the clearance. It does not
// publish and does not resume.
func (c *Control) ClearQuarantine(ctx context.Context, req ControlRequest) (ControlResult, error) {
	if err := c.authorize(ctx); err != nil {
		return ControlResult{}, err
	}
	if err := validateReason(req.Reason, req.Note); err != nil {
		return ControlResult{}, err
	}
	if err := validateSHA(req.SHA); err != nil {
		return ControlResult{}, err
	}
	if err := needGeneration(req); err != nil {
		return ControlResult{}, err
	}
	expected := *req.ExpectedGeneration
	digest := c.requestDigest("clear-quarantine", expected, req.SHA, req.Reason, req.Note)
	if res, ok, err := c.lookup(ctx, digest); err != nil || ok {
		return res, err
	}
	st, err := c.read(ctx)
	if err != nil {
		return ControlResult{}, err
	}
	if st.generation != expected {
		return ControlResult{}, ErrGeneration
	}
	var open bool
	if err = c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM release_quarantines WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL)`,
			c.svc.Workspace, req.SHA).Scan(&open)
	}); err != nil {
		return ControlResult{}, err
	}
	if !open {
		return ControlResult{}, ErrNoQuarantine
	}
	files, err := c.svc.Forge.Tree(ctx, req.SHA)
	if err != nil {
		return ControlResult{}, err
	}
	base := Baseline{SHA: st.sha, ReleaseID: st.releaseID, Generation: st.generation}
	receipt, evalErr := c.svc.evaluate(ctx, operation{full: true, trigger: "clear-quarantine", clearing: req.SHA}, "", base, req.SHA, files)
	if evalErr != nil && !errors.Is(evalErr, ErrRejected) {
		return ControlResult{}, evalErr
	}
	var res ControlResult
	err = c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := c.lock(ctx, tx)
		if err != nil {
			return err
		}
		if err = c.requireRole(ctx, tx); err != nil {
			return err
		}
		if cur.generation != expected {
			return ErrGeneration
		}
		ev := controlEvent{id: uuid.NewString(), kind: "clear-quarantine", reason: req.Reason, note: req.Note, sha: req.SHA, digest: digest,
			expected: &expected, before: cur.generation, after: cur.generation, targetReceipt: receipt.CandidateID}
		if evalErr != nil {
			ev.outcome, ev.outcomeCode = "rejected", receipt.Reason
			res = c.result("clear-quarantine", cur.generation, cur, cur.generation)
			res.Outcome = receipt.Reason
			res.EventID = ev.id
			return c.record(ctx, tx, c.operator.id, ev)
		}
		tag, err := tx.Exec(ctx, `UPDATE release_quarantines SET cleared_at=now(),cleared_by=$3,clear_reason_code=$4,receipt_id=$5
            WHERE workspace_id=$1 AND git_sha=$2 AND cleared_at IS NULL`, c.svc.Workspace, req.SHA, c.operator.id, req.Reason, receipt.CandidateID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNoQuarantine
		}
		if err = tx.QueryRow(ctx, `UPDATE workspaces SET publication_generation=publication_generation+1 WHERE id=$1 RETURNING publication_generation`,
			c.svc.Workspace).Scan(&ev.after); err != nil {
			return err
		}
		ev.outcome = "applied"
		res = c.result("clear-quarantine", cur.generation, cur, ev.after)
		res.EventID = ev.id
		return c.record(ctx, tx, c.operator.id, ev)
	})
	if err == nil && evalErr != nil {
		return res, fmt.Errorf("%w: %s", ErrClearRejected, receipt.Reason)
	}
	return res, err
}

// Resume validates the current Git head under the full release gate. On success
// it returns the workspace to normal mode and queues one operation under the
// new generation. The previous release stays active until that operation
// promotes. If validation fails the workspace stays held.
func (c *Control) Resume(ctx context.Context, req ControlRequest) (ControlResult, error) {
	if err := c.authorize(ctx); err != nil {
		return ControlResult{}, err
	}
	if err := validateReason(req.Reason, req.Note); err != nil {
		return ControlResult{}, err
	}
	if err := needGeneration(req); err != nil {
		return ControlResult{}, err
	}
	expected := *req.ExpectedGeneration
	digest := c.requestDigest("resume", expected, "", req.Reason, req.Note)
	if res, ok, err := c.lookup(ctx, digest); err != nil || ok {
		return res, err
	}
	st, err := c.read(ctx)
	if err != nil {
		return ControlResult{}, err
	}
	if st.generation != expected {
		return ControlResult{}, ErrGeneration
	}
	if !st.held {
		return ControlResult{}, ErrNotHeld
	}
	head, err := c.svc.head(ctx)
	if err != nil {
		return ControlResult{}, err
	}
	base := Baseline{SHA: st.sha, ReleaseID: st.releaseID, Generation: st.generation, Held: true}
	receipt, validateErr := c.svc.validateHead(ctx, base, head)
	if validateErr != nil && !errors.Is(validateErr, ErrRejected) {
		return ControlResult{}, validateErr
	}
	var res ControlResult
	err = c.svc.DB.WithWorkspace(ctx, c.svc.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		cur, err := c.lock(ctx, tx)
		if err != nil {
			return err
		}
		if err = c.requireRole(ctx, tx); err != nil {
			return err
		}
		if cur.generation != expected || !cur.held {
			return ErrGeneration
		}
		ev := controlEvent{id: uuid.NewString(), kind: "resume", reason: req.Reason, note: req.Note, sha: head, digest: digest,
			expected: &expected, before: cur.generation, after: cur.generation, previousRelease: cur.releaseID, previousReceipt: cur.receiptID,
			targetReceipt: receipt.CandidateID}
		if validateErr != nil {
			ev.outcome, ev.outcomeCode = "rejected", receipt.Reason
			res = c.result("resume", cur.generation, cur, cur.generation)
			res.Outcome, res.EventID = receipt.Reason, ev.id
			return c.record(ctx, tx, c.operator.id, ev)
		}
		op, err := c.svc.enqueueTx(ctx, tx, Request{Trigger: "resume", ObservedSHA: head})
		if err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, `UPDATE workspaces SET publication_hold=false,hold_reason_code='',hold_actor='',held_at=NULL,
            publication_generation=publication_generation+1 WHERE id=$1 RETURNING publication_generation`, c.svc.Workspace).Scan(&ev.after); err != nil {
			return err
		}
		ev.outcome, ev.operation = "applied", op
		res = c.result("resume", cur.generation, cur, ev.after)
		res.EventID, res.OperationID = ev.id, op
		return c.record(ctx, tx, c.operator.id, ev)
	})
	if err == nil && validateErr != nil {
		return res, fmt.Errorf("%w: %s", ErrResumeRejected, receipt.Reason)
	}
	return res, err
}

// validateHead runs the release gate on the current head without staging a
// retained index or changing any pointer. It is the same gate a queued release
// operation applies, including merge-evidence checks.
func (s *Service) validateHead(ctx context.Context, base Baseline, head string) (Receipt, error) {
	if base.ReleaseID != "" && base.SHA != "" {
		ancestor, err := s.Forge.IsAncestor(ctx, base.SHA, head)
		if err != nil {
			return Receipt{}, err
		}
		if !ancestor {
			return Receipt{Outcome: "rejected", Reason: "history-diverged"}, fmt.Errorf("%w: history diverged", ErrRejected)
		}
	}
	files, err := s.Forge.Tree(ctx, head)
	if err != nil {
		return Receipt{}, err
	}
	return s.evaluate(ctx, operation{full: true, trigger: "resume"}, "", base, head, files)
}

// finishAndHold rejects a resumed operation and returns the workspace to held
// in one transaction. The runtime role may enter a hold. It cannot leave one.
func (s *Service) finishAndHold(ctx context.Context, op operation, reason string) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		// Lock order is workspace then operation, as in promotion.
		var generation int64
		var held bool
		var releaseID, receiptID string
		if err := tx.QueryRow(ctx, `SELECT publication_generation,publication_hold,coalesce(active_release_id::text,''),
            coalesce(active_publication_receipt_id::text,'') FROM workspaces WHERE id=$1 FOR UPDATE`, s.Workspace).
			Scan(&generation, &held, &releaseID, &receiptID); err != nil {
			return err
		}
		if err := s.lockFinish(ctx, tx, op); err != nil {
			return err
		}
		if err := s.finishTx(ctx, tx, op, "rejected", reason); err != nil {
			return err
		}
		if held {
			return nil
		}
		var after int64
		if err := tx.QueryRow(ctx, `UPDATE workspaces SET publication_hold=true,hold_reason_code='resume-validation-failed',
            hold_actor='publication-worker',held_at=coalesce(held_at,now()),publication_generation=publication_generation+1
            WHERE id=$1 RETURNING publication_generation`, s.Workspace).Scan(&after); err != nil {
			return err
		}
		id := uuid.NewString()
		sum := sha256.Sum256([]byte("worker-hold:" + op.id))
		if _, err := tx.Exec(ctx, `INSERT INTO publication_control_events(workspace_id,id,kind,outcome,actor,reason_code,outcome_code,
            generation_before,generation_after,request_digest,operation_id,previous_release_id,previous_receipt_id)
            VALUES ($1,$2,'hold','applied','publication-worker','resume-validation-failed','',$3,$4,$5,$6,NULLIF($7,'')::uuid,NULLIF($8,'')::uuid)`,
			s.Workspace, id, generation, after, hex.EncodeToString(sum[:]), op.id, releaseID, receiptID); err != nil {
			return err
		}
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "publication-worker", Action: "publication-hold", ObjectType: "workspace",
			ObjectID: s.Workspace, RequestID: id, Details: map[string]any{"event": id, "reason_code": "resume-validation-failed", "operation": op.id,
				"generation_before": generation, "generation_after": after}})
		return err
	})
}
