package workflows

import (
	"context"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// persistEvidence writes the pinned sources and the agent run that produced a proposal.
// Snapshot bodies stay in Postgres. Nothing here writes the knowledge Git repository.
func (s *Steps) persistEvidence(ctx context.Context, gap domain.Gap, prop curator.Proposal) error {
	if s.DB == nil {
		return nil
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if gap.Report.AgentRunID != "" {
			if _, err := tx.Exec(ctx, `
				INSERT INTO agent_runs (workspace_id, id, task_kind, trace_ref, started_at, metadata)
				VALUES ($1, $2, $3, $4, now(), '{}')
				ON CONFLICT (workspace_id, id) DO NOTHING
			`, s.Workspace, gap.Report.AgentRunID, gap.Report.TaskKind, gap.Report.TraceRef); err != nil {
				return err
			}
		}
		for _, ev := range s.Evidence {
			if ev.Classification != "contract" && ev.Classification != "policy" {
				continue
			}
			content := policy.Redact(ev.Content)
			class := ev.Classification
			verification := "unverified"
			if class == "contract" {
				verification = "verified"
			}
			// The snapshot is stored under its registered source connection and
			// is never updated. The same version with another digest is
			// rejected, not overwritten.
			snapID, err := sources.EvidenceSnapshotTx(ctx, tx, s.Workspace, sources.EvidenceInput{SourceID: ev.SourceID, Location: ev.Location,
				Revision: ev.Revision, Digest: ev.Digest, Classification: class, Content: content})
			if err != nil {
				return err
			}
			linkID := uuid.NewSHA1(uuid.NameSpaceURL, []byte(gap.ID+"/"+snapID)).String()
			if _, err := tx.Exec(ctx, `
				INSERT INTO evidence_links (
					id, workspace_id, gap_id, snapshot_id, location, revision, digest, classification, verification_state
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
				ON CONFLICT (id) DO NOTHING
			`, linkID, s.Workspace, gap.ID, snapID, ev.Location, ev.Revision, ev.Digest, class, verification); err != nil {
				return err
			}
		}
		return nil
	})
}
