package feedback

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ReviewInput is a merged pull request seen from the feedback side. The three
// trees are the proposal as opened (base plus edits), the approved pull request
// head and the merged tree. A nil Head means no reviewer commit is known and the
// head is the proposal.
type ReviewInput struct {
	WorkspaceID string
	ProposalID  string
	PRNumber    int
	BaseSHA     string
	HeadSHA     string
	MergeSHA    string
	Proposed    map[string]string
	Head        map[string]string
	Merged      map[string]string
	// Paths are the paths the proposal edited.
	Paths []string
	// EditPathsOnly limits the comparison to Paths. It is set when the base tree
	// is not available from the same forge as the head, for example in a local
	// fixture, so unrelated files cannot look like human edits.
	EditPathsOnly bool
	// Attribute returns a verified forge identity for a change, for example
	// from review or commit metadata. Nil, or ok=false, labels the change
	// unknown. A commit author name alone is never a verified identity, and no
	// attribution makes a change authoritative.
	Attribute func(path, stage string) (actor string, ok bool)
}

// CaptureResult counts what one capture did. It carries no text.
type CaptureResult struct {
	Changes   int
	Recorded  int
	Duplicate int
	Withheld  int
	Unknown   int
	Dropped   int
}

var unsafePathRune = regexp.MustCompile(`[^A-Za-z0-9._~/@:+%-]`)

// CaptureReview records what a human changed in a proposal as semantic hunks
// (addition, deletion or replacement, with path and digest) and one
// review-comment feedback per hunk. It is idempotent per pull request and
// change digest, so a replayed webhook, a retried activity or a second
// publication pass records nothing new. An unchanged merge records nothing and
// so cannot start a follow-up. The feedback is classified review-comment at
// task scope: it is not learnable until a reviewer classifies it, and it never
// opens a gap. No source text goes to the audit chain.
func (s Store) CaptureReview(ctx context.Context, in ReviewInput) (CaptureResult, error) {
	var res CaptureResult
	if err := s.ready(); err != nil {
		return res, err
	}
	if err := domain.ValidateWorkspaceID(in.WorkspaceID); err != nil {
		return res, err
	}
	if _, err := uuid.Parse(in.ProposalID); err != nil || in.MergeSHA == "" {
		return res, invalid(CodeInvalidDecision)
	}
	head := in.Head
	if head == nil {
		head = in.Proposed
	}
	touched := map[string]bool{}
	for _, p := range in.Paths {
		touched[p] = true
	}
	if in.Head != nil && !in.EditPathsOnly {
		for p, body := range in.Head {
			if b, ok := in.Proposed[p]; !ok || b != body {
				touched[p] = true
			}
		}
		for p := range in.Proposed {
			if _, ok := in.Head[p]; !ok {
				touched[p] = true
			}
		}
	}
	paths := slices.Sorted(maps.Keys(touched))
	changes := append(DiffTrees(in.Proposed, head, paths, StageReviewEdit), DiffTrees(head, in.Merged, paths, StageMergeEdit)...)
	res.Changes = len(changes)
	if len(changes) > MaxChangesPerPR {
		res.Dropped = len(changes) - MaxChangesPerPR
		changes = changes[:MaxChangesPerPR]
	}
	if len(changes) == 0 {
		return res, nil
	}
	err := s.DB.WithWorkspace(ctx, in.WorkspaceID, func(ctx context.Context, tx pgx.Tx) error {
		res = CaptureResult{Changes: res.Changes, Dropped: res.Dropped}
		for _, ch := range changes {
			var seen bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM review_corrections WHERE workspace_id=$1 AND proposal_id::text=$2 AND pr_number=$3 AND change_digest=$4)`,
				in.WorkspaceID, in.ProposalID, in.PRNumber, ch.Digest).Scan(&seen); err != nil {
				return err
			}
			if seen {
				res.Duplicate++
				continue
			}
			actor, verified := "", false
			if in.Attribute != nil {
				actor, verified = in.Attribute(ch.Path, ch.Stage)
				verified = verified && domain.ValidClientActorID(actor)
			}
			if !verified {
				res.Unknown++
			}
			feedbackID, withheld, err := s.captureFeedback(ctx, tx, in, ch, actor, verified)
			if err != nil {
				return err
			}
			if withheld != "" {
				res.Withheld++
			}
			attribution := "unknown"
			var attributed any
			if verified {
				attribution, attributed = "forge-verified", actor
			}
			var fb any
			if feedbackID != "" {
				fb = feedbackID
			}
			if _, err := tx.Exec(ctx, `INSERT INTO review_corrections(workspace_id,id,proposal_id,pr_number,base_sha,head_sha,merge_sha,path,stage,change_kind,
				change_digest,added_lines,removed_lines,attribution,attributed_actor,feedback_id,withheld_reason,created_at)
				VALUES($1,$2,$3::uuid,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16::uuid,$17,$18) ON CONFLICT DO NOTHING`,
				in.WorkspaceID, uuid.NewString(), in.ProposalID, in.PRNumber, in.BaseSHA, in.HeadSHA, in.MergeSHA, ch.Path, ch.Stage, ch.Kind, ch.Digest,
				len(ch.Added), len(ch.Removed), attribution, attributed, fb, withheld, s.now()); err != nil {
				return err
			}
			res.Recorded++
		}
		_, err := audit.Append(ctx, tx, in.WorkspaceID, audit.Event{Actor: "publisher", Action: "review-corrections-captured", ObjectType: "proposal",
			ObjectID: in.ProposalID, Details: map[string]any{"pr": in.PRNumber, "recorded": res.Recorded, "duplicate": res.Duplicate,
				"withheld": res.Withheld, "unknown_attribution": res.Unknown, "dropped": res.Dropped}})
		return err
	})
	if err != nil {
		return res, fmt.Errorf("capture review corrections: %w", err)
	}
	return res, nil
}

// captureFeedback stores the sanitised excerpt of one change. A credential or
// invalid text is withheld: the change is still recorded by digest, with no
// text.
func (s Store) captureFeedback(ctx context.Context, tx pgx.Tx, in ReviewInput, ch Change, actor string, verified bool) (id, withheld string, err error) {
	text, screen, _, serr := sanitise(ch.excerpt())
	if errors.Is(serr, ErrSecret) {
		return "", "secret", nil
	}
	if serr != nil {
		return "", "invalid-text", nil
	}
	uri, err := s.uriForPath(ctx, tx, in.WorkspaceID, ch.Path, in.BaseSHA)
	if err != nil {
		return "", "", err
	}
	if !verified {
		actor = "unknown"
	}
	revision := in.BaseSHA
	if revision == "" || len(revision) > 64 {
		revision = "unknown"
	}
	row := newRow{ws: in.WorkspaceID, uri: uri, revision: revision, actor: actor, role: "unknown", channel: ChannelPRDiff,
		event: "pr:" + in.ProposalID + ":" + ch.Digest[:32], text: text, screen: screen, subject: in.ProposalID, trusted: true}
	ack, err := s.insert(ctx, tx, row)
	if err != nil {
		return "", "", err
	}
	return ack.ID, "", nil
}

// uriForPath finds the knowledge URI of a changed path from the indexed items,
// preferring the base release. A path the index does not know gets a stable
// unmapped URI that matches no exact reference.
func (s Store) uriForPath(ctx context.Context, tx pgx.Tx, ws, path, base string) (string, error) {
	var uri string
	err := tx.QueryRow(ctx, `SELECT uri FROM knowledge_items WHERE workspace_id=$1 AND path=$2 ORDER BY (git_sha=$3) DESC, created_at DESC, id DESC LIMIT 1`,
		ws, path, base).Scan(&uri)
	if err == nil && uriPattern.MatchString(uri) {
		return uri, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("find knowledge uri for path: %w", err)
	}
	safe := unsafePathRune.ReplaceAllString(path, "_")
	if len(safe) > 400 {
		safe = safe[:400]
	}
	return "kb://unmapped/" + safe, nil
}
