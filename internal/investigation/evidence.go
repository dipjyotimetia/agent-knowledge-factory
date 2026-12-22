package investigation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/jackc/pgx/v5"
)

// SourceCheck decides, before anything is fetched, whether a configured
// source may be read for an attempt. reason is a stable, content-free code.
type SourceCheck func(ctx context.Context, sourceID string) (allowed bool, reason string, err error)

// Skip records a configured source or a fetched document that an attempt did
// not use, and why. It holds no content.
type Skip struct {
	SourceID string
	Location string
	Reason   string
}

// EvidenceLoad collects an attempt's evidence. It asks check before it
// contacts a source and reports the sources it skipped.
type EvidenceLoad func(ctx context.Context, in Input, check SourceCheck) ([]curator.Evidence, []Skip, error)

// AuditEvidenceSkipped is the audit action that records a source or document
// an attempt skipped.
const AuditEvidenceSkipped = "evidence-skipped"

// SourceAllowed is the SourceCheck of the store's workspace: the source-level
// answer of source_access_allowed, the same decision serving and publication
// use. A source that is not workspace-shareable, whose attestation or
// permission check lapsed, or that is retired or unregistered is denied.
func (s Store) SourceAllowed(ctx context.Context, sourceID string) (bool, string, error) {
	var d sources.Decision
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		d, err = sources.DecideTx(ctx, tx, s.Workspace, sources.Ref{SourceID: sourceID})
		return err
	})
	if err != nil {
		return false, "", fmt.Errorf("decide evidence source access: %w", err)
	}
	return d.Allowed, d.Reason, nil
}

// Evidence returns the attempt's pinned evidence. On first use it calls load,
// with SourceAllowed as the check, and stores what it returns, so a retry
// reads the same evidence. A source that is denied is never fetched; a
// document that cannot be stored (incomplete, over 1 MiB, holding a NUL, a
// secret, or conflicting with a stored version) or whose
// source or object is denied is skipped and audited. One bad source never
// fails the attempt. Evidence whose source stopped being shareable after it
// was stored is left out on read.
func (s Store) Evidence(ctx context.Context, in Input, load EvidenceLoad) ([]curator.Evidence, error) {
	var ready bool
	if err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT evidence_ready FROM investigation_attempts WHERE (workspace_id,id)=($1,$2)`, s.Workspace, in.AttemptID).Scan(&ready)
	}); err != nil {
		return nil, fmt.Errorf("read evidence state: %w", err)
	}
	if !ready {
		evidence, skipped, err := load(ctx, in, s.SourceAllowed)
		if err != nil {
			return nil, fmt.Errorf("load evidence: %w", err)
		}
		if err = s.writeEvidence(ctx, in, evidence, skipped); err != nil {
			return nil, fmt.Errorf("write evidence: %w", err)
		}
	}
	var out []curator.Evidence
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT a.evidence_id,p.location,p.revision,a.digest,p.classification,p.content,p.digest,coalesce(p.source_id,''),
            p.source_id IS NULL OR source_access_allowed(p.workspace_id,p.source_id,p.location), p.purged_at IS NOT NULL
            FROM attempt_evidence a JOIN source_snapshots p ON (p.workspace_id,p.id)=(a.workspace_id,a.snapshot_id)
            WHERE (a.workspace_id,a.attempt_id)=($1,$2) ORDER BY a.evidence_id`, s.Workspace, in.AttemptID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ev curator.Evidence
			var digest string
			var allowed, purged bool
			if err := rows.Scan(&ev.ID, &ev.Location, &ev.Revision, &ev.Digest, &ev.Classification, &ev.Content, &digest, &ev.SourceID, &allowed, &purged); err != nil {
				return err
			}
			if !allowed || (purged && ev.Content == "") {
				// The source stopped being shareable, or its body was purged,
				// after this evidence was stored. No later step may read it,
				// and the rest of the attempt's evidence still stands.
				slog.WarnContext(ctx, "attempt evidence left out: source no longer shareable or purged", "attempt", in.AttemptID, "source", ev.SourceID)
				continue
			}
			if digest != ev.Digest || ev.Content == "" {
				return ErrMismatch
			}
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out, wrap("read evidence", err)
}

// unusable names why a fetched document cannot be stored as evidence, or
// returns "" when it can.
func unusable(ev curator.Evidence) string {
	switch {
	case ev.ID == "" || ev.Location == "" || ev.Digest == "" || ev.Revision == "" || ev.Content == "":
		return "incomplete"
	case len(ev.Content) > 1<<20:
		return "oversize"
	case strings.ContainsRune(ev.Content, 0):
		return "nul-byte"
	case policy.Redact(ev.Content) != ev.Content:
		return "secret"
	}
	return ""
}

func (s Store) writeEvidence(ctx context.Context, in Input, evidence []curator.Evidence, skipped []Skip) error {
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var ready bool
		if err := tx.QueryRow(ctx, `SELECT evidence_ready FROM investigation_attempts WHERE (workspace_id,id)=($1,$2) FOR UPDATE`,
			s.Workspace, in.AttemptID).Scan(&ready); err != nil {
			return err
		}
		if ready {
			return nil
		}
		skipped = slices.Clone(skipped)
		for _, ev := range evidence {
			if reason := unusable(ev); reason != "" {
				// The body is never stored and never named in the record.
				skipped = append(skipped, Skip{SourceID: ev.SourceID, Location: ev.Location, Reason: reason})
				continue
			}
			if ev.SourceID != "" {
				// The loader asked before fetching; the object itself (a
				// revoked location, a tag the untagged reader may not see) is
				// decided here, before anything is stored.
				d, err := sources.DecideTx(ctx, tx, s.Workspace, sources.Ref{SourceID: ev.SourceID, Location: ev.Location})
				if err != nil {
					return err
				}
				if !d.Allowed {
					skipped = append(skipped, Skip{SourceID: ev.SourceID, Location: ev.Location, Reason: "source-" + d.Reason})
					continue
				}
			}
			id, err := sources.EvidenceSnapshotTx(ctx, tx, s.Workspace, sources.EvidenceInput{SourceID: ev.SourceID, Location: ev.Location, Revision: ev.Revision,
				Digest: ev.Digest, Classification: ev.Classification, Content: ev.Content})
			switch {
			case errors.Is(err, sources.ErrVersionConflict):
				skipped = append(skipped, Skip{SourceID: ev.SourceID, Location: ev.Location, Reason: "version-conflict"})
				continue
			case errors.Is(err, sources.ErrUnknownSource):
				skipped = append(skipped, Skip{SourceID: ev.SourceID, Location: ev.Location, Reason: "source-unregistered"})
				continue
			case err != nil:
				return err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO attempt_evidence(workspace_id,attempt_id,evidence_id,snapshot_id,digest)
                VALUES($1,$2,$3,$4,$5)`, s.Workspace, in.AttemptID, ev.ID, id, ev.Digest); err != nil {
				return err
			}
		}
		for _, skip := range skipped {
			if _, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "investigation", Action: AuditEvidenceSkipped,
				ObjectType: "attempt", ObjectID: in.AttemptID,
				Details: map[string]string{"source_id": skip.SourceID, "location": skip.Location, "reason": skip.Reason}}); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE investigation_attempts SET evidence_ready=true WHERE (workspace_id,id)=($1,$2)`, s.Workspace, in.AttemptID)
		return err
	})
}

// Feedback selects and returns the observations this attempt may use as leads.
// The selection is feedback classification's ListRelevantFeedback: exact knowledge refs of the
// gap at the base release, the gap's explicit candidate links and runs its own
// actors own, durable workspace-scope corrections only, at most 20, in stable
// order. It is recorded once per attempt, so a retry sees the same set. Nothing
// is marked consumed and no other attempt's feedback is touched.
func (s Store) Feedback(ctx context.Context, in Input) ([]string, error) {
	var out []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var ready bool
		if err := tx.QueryRow(ctx, `SELECT feedback_ready FROM investigation_attempts WHERE (workspace_id,id)=($1,$2)`, s.Workspace, in.AttemptID).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			var refs []string
			var run *string
			var release string
			if err := tx.QueryRow(ctx, `SELECT g.knowledge_refs, g.agent_run_id, r.git_sha FROM gap_reports g
				JOIN knowledge_releases r ON r.workspace_id=g.workspace_id AND r.id=$3
				WHERE g.workspace_id=$1 AND g.id=$2`, s.Workspace, in.GapID, in.BaseReleaseID).Scan(&refs, &run, &release); err != nil {
				return err
			}
			runs := []string{}
			if run != nil {
				runs = append(runs, *run)
			}
			picked, err := feedback.Store{DB: s.DB}.RelevantTx(ctx, tx, s.Workspace, in.AttemptID, feedback.Workspace(s.Workspace), refs, runs, release)
			if err != nil {
				return err
			}
			for _, f := range picked {
				if _, err := tx.Exec(ctx, `INSERT INTO attempt_feedback(workspace_id,attempt_id,feedback_id) VALUES($1,$2,$3::uuid) ON CONFLICT DO NOTHING`,
					s.Workspace, in.AttemptID, f.ID); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE investigation_attempts SET feedback_ready=true WHERE (workspace_id,id)=($1,$2)`,
				s.Workspace, in.AttemptID); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT f.observation FROM feedback f JOIN attempt_feedback a ON (a.workspace_id,a.feedback_id)=(f.workspace_id,f.id)
            JOIN feedback_current c ON (c.workspace_id,c.feedback_id)=(f.workspace_id,f.id)
            WHERE (a.workspace_id,a.attempt_id)=($1,$2) AND f.content_removed_at IS NULL AND f.screen='clean'
              AND c.status IN ('classified','linked') ORDER BY f.created_at,f.id`, s.Workspace, in.AttemptID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				return err
			}
			out = append(out, body)
		}
		return rows.Err()
	})
	return out, wrap("select attempt feedback", err)
}

func (s Store) releaseFeedback(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, `DELETE FROM attempt_feedback WHERE workspace_id=$1 AND attempt_id=$2`, s.Workspace, id)
	return err
}

// FeedbackIDs lists the feedback recorded for the attempt by Feedback, in ID
// order. It reads the attempt's own selection and nothing else.
func (s Store) FeedbackIDs(ctx context.Context, in Input) ([]string, error) {
	var out []string
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT a.feedback_id::text FROM attempt_feedback a JOIN feedback_current c
			ON (c.workspace_id,c.feedback_id)=(a.workspace_id,a.feedback_id)
			WHERE (a.workspace_id,a.attempt_id)=($1,$2) AND c.status IN ('classified','linked') ORDER BY a.feedback_id`, s.Workspace, in.AttemptID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return out, wrap("list attempt feedback", err)
}
