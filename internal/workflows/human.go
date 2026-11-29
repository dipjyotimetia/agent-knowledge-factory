package workflows

import (
	"context"
	"maps"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/feedback"
)

// treeReader reads an immutable tree at a commit. publish.Publisher and
// publish.Forge both satisfy it. It is a read, never a write.
type treeReader interface {
	Tree(ctx context.Context, sha string) (map[string]string, error)
}

// reviewedPR is the forge-reported identity of a merged pull request.
type reviewedPR struct {
	Number   int
	BaseSHA  string
	HeadSHA  string
	MergeSHA string
}

// captureReview records what a human changed in a merged proposal. It
// replaces the old line-heuristic HumanLines and its direct gap report. It
// compares three trees: the proposal as opened (base plus its edits), the exact
// approved pull request head and the final merged tree, and it stores bounded
// sanitised hunks (addition, deletion, replacement) with path and digest,
// idempotent per pull request and digest. The result is review-comment
// feedback at task scope. It is never learnable until a reviewer classifies it,
// so no follow-up gap or pull request starts from an edit, and an unchanged
// merge records nothing. Attribution is unknown unless the resolver returns a
// verified forge identity. A commit author name is not accepted as one.
func captureReview(ctx context.Context, store *feedback.Store, forge treeReader, workspace, proposalID string, edits map[string]string,
	pr reviewedPR, attribute func(path, stage string) (string, bool)) (feedback.CaptureResult, error) {
	if store == nil || store.DB == nil || pr.MergeSHA == "" {
		return feedback.CaptureResult{}, nil
	}
	proposed := map[string]string{}
	pathsOnly := pr.BaseSHA == ""
	if !pathsOnly {
		base, err := forge.Tree(ctx, pr.BaseSHA)
		if err != nil {
			return feedback.CaptureResult{}, err
		}
		proposed = maps.Clone(base)
	}
	maps.Copy(proposed, edits)
	var head map[string]string
	if pr.HeadSHA != "" {
		var err error
		if head, err = forge.Tree(ctx, pr.HeadSHA); err != nil {
			return feedback.CaptureResult{}, err
		}
	}
	merged, err := forge.Tree(ctx, pr.MergeSHA)
	if err != nil {
		return feedback.CaptureResult{}, err
	}
	paths := make([]string, 0, len(edits))
	for path := range edits {
		paths = append(paths, path)
	}
	return store.CaptureReview(ctx, feedback.ReviewInput{
		WorkspaceID: workspace, ProposalID: proposalID, PRNumber: pr.Number, BaseSHA: pr.BaseSHA, HeadSHA: pr.HeadSHA, MergeSHA: pr.MergeSHA,
		Proposed: proposed, Head: head, Merged: merged, Paths: paths, EditPathsOnly: pathsOnly, Attribute: attribute,
	})
}
