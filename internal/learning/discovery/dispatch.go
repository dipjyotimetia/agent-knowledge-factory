package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/jackc/pgx/v5"
)

// DispatchResult reports one Dispatch call. It carries counts only.
type DispatchResult struct {
	Paused bool
	// Claimed is the number of eligible candidates linked in this call.
	Claimed int
	// Created is the number of gaps created or recovered.
	Created int
	// Started is the number of investigations queued.
	Started int
	// Failed counts links parked for an operator.
	Failed int
	// Backlog is the number of eligible gap-creating candidates without a link.
	// Quota excess waits here. It is never dropped.
	Backlog int
	// QuotaRemaining is how many new gaps today's quota still allows.
	QuotaRemaining int
}

// Dispatch moves eligible candidates toward gaps. It first recovers links left
// by a crash, then claims new candidates within the daily quota, then creates
// gaps and queues investigations. Every step is idempotent.
func (s *Service) Dispatch(ctx context.Context) (DispatchResult, error) {
	var res DispatchResult
	if err := s.ready(); err != nil {
		return res, err
	}
	if !s.Settings.Enabled {
		return res, ErrDisabled
	}
	if s.Paused {
		res.Paused = true
		return res, nil
	}
	if s.Gaps == nil || s.Starter == nil {
		return res, ErrNotConfigured
	}
	claimed, err := s.Claim(ctx)
	if err != nil {
		return res, err
	}
	res.Claimed = claimed
	if err := s.Complete(ctx, &res); err != nil {
		return res, err
	}
	res.Backlog, res.QuotaRemaining, err = s.backlog(ctx)
	if err != nil {
		return res, fmt.Errorf("dispatch backlog: %w", err)
	}
	return res, nil
}

// Claim links eligible gap-creating candidates to pending outbox rows, best
// score first and then by signature, up to the remaining daily quota. The link,
// the status change and the audit record commit together. It creates no gap.
func (s *Service) Claim(ctx context.Context) (int, error) {
	if err := s.ready(); err != nil {
		return 0, err
	}
	now := s.now()
	claimed := 0
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		claimed = 0 // the count is reported only if the transaction commits
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "learning-quota:"+s.WorkspaceID); err != nil {
			return err
		}
		var used int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM candidate_gap_links WHERE workspace_id=$1 AND created_at > $2`,
			s.WorkspaceID, now.Add(-24*time.Hour)).Scan(&used); err != nil {
			return err
		}
		remaining := min(s.Settings.MaxNewGaps-used, ClaimBatch)
		if remaining <= 0 {
			return nil
		}
		type pick struct{ id, family, kind string }
		var picks []pick
		// One query per kind so a kind with its own daily quota (procedure mining) cannot
		// use more than that quota or crowd out the others. Kinds run in a
		// fixed order and each takes its best scores first.
		left := remaining
		for _, kind := range s.gapKinds() {
			if left <= 0 {
				break
			}
			var kindUsed int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM candidate_gap_links l JOIN learning_candidates c
				ON (c.workspace_id,c.id)=(l.workspace_id,l.candidate_id) WHERE l.workspace_id=$1 AND c.kind=$2 AND l.created_at > $3`,
				s.WorkspaceID, kind, now.Add(-24*time.Hour)).Scan(&kindUsed); err != nil {
				return err
			}
			take := min(left, s.Settings.PerDayFor(learning.Kind(kind))-kindUsed)
			if take <= 0 {
				continue
			}
			rows, err := tx.Query(ctx, `SELECT c.id::text, c.family, c.kind FROM learning_candidates c
				WHERE c.workspace_id=$1 AND c.detector_version=$2 AND c.status='eligible' AND c.kind = $3
				AND NOT EXISTS (SELECT 1 FROM candidate_gap_links l WHERE (l.workspace_id,l.candidate_id)=(c.workspace_id,c.id))
				ORDER BY c.score DESC, c.signature ASC, c.id ASC LIMIT $4 FOR UPDATE OF c`,
				s.WorkspaceID, learning.DetectorVersion, kind, take)
			if err != nil {
				return err
			}
			got := 0
			for rows.Next() {
				var p pick
				if err := rows.Scan(&p.id, &p.family, &p.kind); err != nil {
					rows.Close()
					return err
				}
				picks = append(picks, p)
				got++
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			left -= got
		}
		for _, p := range picks {
			prior, err := s.priorVerifiedGap(ctx, tx, p.id, p.family)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO candidate_gap_links(workspace_id,candidate_id,state,client_event_id,recurrence_of,created_at)
				VALUES($1,$2,'pending',$3,NULLIF($4,'')::uuid,$5)`, s.WorkspaceID, p.id, ClientEventID(p.id), prior, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE learning_candidates SET status='linked', updated_at=$3 WHERE workspace_id=$1 AND id=$2`,
				s.WorkspaceID, p.id, now); err != nil {
				return err
			}
			if _, err := audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
				Actor: GapActor, Action: "learning-candidate-linked", ObjectType: "learning_candidate", ObjectID: p.id,
				Details: map[string]any{"kind": p.kind, "recurrence": prior != ""},
			}); err != nil {
				return err
			}
			claimed++
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("claim candidates: %w", err)
	}
	return claimed, nil
}

// ClientEventID is the idempotency key of the gap created for a candidate.
func ClientEventID(candidateID string) string { return "candidate:" + candidateID }

func (s *Service) gapKinds() []string {
	var out []string
	for kind, spec := range s.Kinds {
		if spec.CreatesGap {
			out = append(out, string(kind))
		}
	}
	slices.Sort(out)
	return out
}

// priorVerifiedGap finds the newest verified gap of an earlier candidate in the
// same family. A recurrence links to it. It never changes that gap.
func (s *Service) priorVerifiedGap(ctx context.Context, tx pgx.Tx, candidate, family string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT g.id::text FROM candidate_gap_links l
		JOIN learning_candidates c ON (c.workspace_id,c.id)=(l.workspace_id,l.candidate_id)
		JOIN gap_reports g ON (g.workspace_id,g.id)=(l.workspace_id,l.gap_id)
		WHERE l.workspace_id=$1 AND c.family=$2 AND c.id<>$3 AND g.state='verified'
		ORDER BY l.created_at DESC, l.candidate_id DESC LIMIT 1`, s.WorkspaceID, family, candidate).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

type link struct {
	candidate  string
	state      string
	gap        string
	recurrence string
	attempts   int
}

// Complete drives every pending or created link to started. A pending link
// gets its gap through the existing gap service, keyed by the idempotent
// client event ID, so a link retried after a crash returns the same gap. A
// created link gets its investigation through the canonical start path.
func (s *Service) Complete(ctx context.Context, res *DispatchResult) error {
	if err := s.ready(); err != nil {
		return err
	}
	if s.Gaps == nil || s.Starter == nil {
		return ErrNotConfigured
	}
	links, err := s.openLinks(ctx)
	if err != nil {
		return err
	}
	for _, l := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		if l.state == "pending" {
			if err := s.createGap(ctx, &l, res); err != nil {
				return err
			}
		}
		if l.state == "created" {
			if err := s.startGap(ctx, l, res); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) openLinks(ctx context.Context) ([]link, error) {
	var out []link
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT candidate_id::text, state, coalesce(gap_id::text,''), coalesce(recurrence_of::text,''), attempts
			FROM candidate_gap_links WHERE workspace_id=$1 AND state IN ('pending','created') ORDER BY created_at, candidate_id LIMIT $2`,
			s.WorkspaceID, ClaimBatch*2)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l link
			if err := rows.Scan(&l.candidate, &l.state, &l.gap, &l.recurrence, &l.attempts); err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("list open links: %w", err)
	}
	return out, nil
}

func (s *Service) createGap(ctx context.Context, l *link, res *DispatchResult) error {
	cand, err := s.getCandidate(ctx, l.candidate)
	if err != nil {
		return err
	}
	report := BuildReport(s.WorkspaceID, cand, s.Settings)
	if build := s.Reports[cand.Kind]; build != nil {
		built, err := build(ctx, s.WorkspaceID, cand, s.Settings)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logFailure(ctx, l.candidate, "report-failed", err)
			return s.recordFailure(ctx, *l, "report-failed", false, res)
		}
		report = built
	}
	if err := domain.ValidateReport(report); err != nil {
		logFailure(ctx, l.candidate, "rejected-invalid", err)
		return s.recordFailure(ctx, *l, "rejected-invalid", true, res)
	}
	effect := ""
	if l.recurrence != "" && s.Effects != nil {
		// The effect is a label on the link. Without it the gap is still filed.
		if _, reason, err := s.Effects.GapEffective(ctx, l.recurrence); err == nil {
			effect = reason
		} else {
			slog.Default().WarnContext(ctx, "learning dispatch: recurrence effect unavailable", "candidate", l.candidate, "err", err)
		}
	}
	principal := auth.Principal{WorkspaceID: s.WorkspaceID, ActorID: domain.DetectorActor}
	gap, err := s.Gaps.ReportRecurrence(ctx, report, principal, l.recurrence)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, gaps.ErrSecret) {
			return s.recordFailure(ctx, *l, "rejected-secret", true, res)
		}
		logFailure(ctx, l.candidate, "transient", err)
		return s.recordFailure(ctx, *l, "transient", false, res)
	}
	target := gap.ID
	if gap.CanonicalID != "" {
		target = gap.CanonicalID
	}
	now := s.now()
	won := false
	err = s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE candidate_gap_links SET state='created', gap_id=$3, gap_created_at=$4, recurrence_effect=$5,
			attempts=attempts+1, last_error_code='' WHERE workspace_id=$1 AND candidate_id=$2 AND state='pending'`,
			s.WorkspaceID, l.candidate, gap.ID, now, strings.ToLower(effect))
		if err != nil {
			return err
		}
		// Another dispatcher moved the link first: it audits and starts it.
		if won = tag.RowsAffected() == 1; !won {
			return nil
		}
		_, err = audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
			Actor: GapActor, Action: "learning-gap-created", ObjectType: "learning_candidate", ObjectID: l.candidate,
			Details: map[string]any{"gap_id": gap.ID, "duplicate": gap.CanonicalID != "", "recurrence": l.recurrence != ""},
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("record created gap: %w", err)
	}
	if !won {
		return nil
	}
	l.state, l.gap = "created", target
	res.Created++
	return nil
}

func (s *Service) startGap(ctx context.Context, l link, res *DispatchResult) error {
	target := l.gap
	if target == "" {
		return nil
	}
	// Without the canonical id the investigation starts on the gap itself.
	if canonical, err := s.canonicalGap(ctx, target); err != nil {
		slog.Default().WarnContext(ctx, "learning dispatch: canonical gap lookup failed", "candidate", l.candidate, "err", err)
	} else if canonical != "" {
		target = canonical
	}
	if err := s.Starter.StartInvestigation(ctx, target); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logFailure(ctx, l.candidate, "start-failed", err)
		return s.recordFailure(ctx, l, "start-failed", false, res)
	}
	now := s.now()
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE candidate_gap_links SET state='started', started_at=$3, last_error_code=''
			WHERE workspace_id=$1 AND candidate_id=$2 AND state='created'`, s.WorkspaceID, l.candidate, now)
		return err
	})
	if err == nil {
		res.Started++
	}
	return err
}

func (s *Service) canonicalGap(ctx context.Context, gapID string) (string, error) {
	var id string
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT coalesce(canonical_gap_id, id)::text FROM gap_reports WHERE workspace_id=$1 AND id=$2`,
			s.WorkspaceID, gapID).Scan(&id)
	})
	if err != nil {
		return id, fmt.Errorf("canonical gap: %w", err)
	}
	return id, nil
}

// logFailure logs the error behind a fixed failure code. Only the code is
// stored on the link; the error text stays in the process log.
func logFailure(ctx context.Context, candidate, code string, err error) {
	slog.Default().WarnContext(ctx, "learning dispatch failed", "candidate", candidate, "code", code, "err", err)
}

// recordFailure counts an attempt. A permanent rejection, or too many failed
// attempts to create the gap, parks the link as failed for an operator. A
// transient failure leaves it for the next dispatch. A failure to queue the
// investigation never parks the link: the gap exists and stays in state new, so
// the periodic drain also finds it. The stored code is a fixed word, never
// error text.
func (s *Service) recordFailure(ctx context.Context, l link, code string, permanent bool, res *DispatchResult) error {
	failed := permanent || (l.state == "pending" && l.attempts+1 >= MaxLinkAttempts)
	err := s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		state := l.state
		if failed {
			state = "failed"
		}
		if _, err := tx.Exec(ctx, `UPDATE candidate_gap_links SET attempts=attempts+1, last_error_code=$3, state=$4
			WHERE workspace_id=$1 AND candidate_id=$2`, s.WorkspaceID, l.candidate, code, state); err != nil {
			return err
		}
		if !failed {
			return nil
		}
		_, err := audit.Append(ctx, tx, s.WorkspaceID, audit.Event{
			Actor: GapActor, Action: "learning-link-failed", ObjectType: "learning_candidate", ObjectID: l.candidate,
			Details: map[string]any{"code": code, "attempts": l.attempts + 1},
		})
		return err
	})
	if failed && err == nil {
		res.Failed++
	}
	return err
}

func (s *Service) backlog(ctx context.Context) (backlog, remaining int, err error) {
	now := s.now()
	err = s.DB.WithWorkspace(ctx, s.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM learning_candidates c WHERE c.workspace_id=$1 AND c.status='eligible'
			AND c.kind = ANY($2::text[]) AND NOT EXISTS (SELECT 1 FROM candidate_gap_links l WHERE (l.workspace_id,l.candidate_id)=(c.workspace_id,c.id))`,
			s.WorkspaceID, s.gapKinds()).Scan(&backlog); err != nil {
			return err
		}
		var used int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM candidate_gap_links WHERE workspace_id=$1 AND created_at > $2`,
			s.WorkspaceID, now.Add(-24*time.Hour)).Scan(&used); err != nil {
			return err
		}
		remaining = max(s.Settings.MaxNewGaps-used, 0)
		return nil
	})
	if err != nil {
		return backlog, remaining, fmt.Errorf("read gap quota: %w", err)
	}
	return backlog, remaining, nil
}

// BuildReport builds the gap for a candidate. Every field comes from typed
// candidate columns and fixed text: no run text, correction text, tool
// argument, run ID or actor appears. The report is a labelled hypothesis. The
// curator must resolve every claim to pinned evidence before it can propose.
func BuildReport(workspace string, c learning.Candidate, st Settings) domain.GapReport {
	task := learning.SafeTask(c.Scope)
	window := st.Window.Round(time.Hour).String()
	signal, category := signalText(c.FailureClass)
	entity := learning.SafeEntity(c.Entity)
	subject := "no specific knowledge entity"
	var refs []string
	if entity != learning.EntityNone {
		subject = "knowledge " + entity
		refs = []string{entity}
	}
	observed := fmt.Sprintf("Automated detector hypothesis, not a confirmed cause. Agents repeatedly showed %s for task kind %s, involving %s, at release %s. "+
		"The detector correlates repeated runs and does not claim why they failed.", signal, task, subject, learning.SafeRelease(c.ObservedRelease))
	summary := fmt.Sprintf("Hypothesis: %s in %d distinct runs of task kind %s within %s", signal, c.DistinctRunCount, task, window)
	return domain.GapReport{
		WorkspaceID:   workspace,
		AgentRunID:    "detector-" + c.ID,
		TaskKind:      task,
		Category:      category,
		Summary:       summary,
		Observed:      observed,
		Expected:      "Approved knowledge for this task that avoids the observed signal. Verify against pinned source evidence before proposing any change.",
		KnowledgeRefs: refs,
		ClientEventID: ClientEventID(c.ID),
		Severity:      string(c.Severity),
	}
}

func signalText(reason learning.Reason) (text, category string) {
	switch reason {
	case learning.ReasonRetrievalEmpty:
		return "an empty knowledge retrieval followed by task failure", domain.CategoryRetrievalFailure
	case learning.ReasonStaleRef:
		return "stale or wrong guidance errors after citing knowledge", domain.CategoryStaleInstruction
	case learning.ReasonCheckFailed:
		return "a failed independent task check after citing knowledge", domain.CategoryStaleInstruction
	case learning.ReasonHumanCorrection:
		return "human corrections of the agent after citing knowledge", domain.CategoryStaleInstruction
	case learning.ReasonHumanFlag:
		return "people re-asking, showing frustration or reporting knowledge wrong or missing after the agent cited knowledge", domain.CategoryStaleInstruction
	case learning.ReasonSourceChanged:
		return "a change in a source that approved knowledge cites", domain.CategoryStaleInstruction
	case learning.ReasonSourceDeleted:
		return "the deletion of a source that approved knowledge cites", domain.CategoryStaleInstruction
	case learning.ReasonSourcePermission:
		return "a permission change on a source that approved knowledge cites", domain.CategoryStaleInstruction
	}
	return "a repeated failure signal", domain.CategoryStaleInstruction
}
