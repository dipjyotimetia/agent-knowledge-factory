package retrieval

import (
	"context"
	"errors"
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
)

// ListRequest is the knowledge_list input. It names what kind of item to list
// and where a page starts, never a workspace, release, revision or candidate:
// a list reads the active release of the caller's workspace only.
type ListRequest struct {
	// Type is concept, skill or data-access. Empty lists every type.
	Type string `json:"type,omitempty"`
	// Cursor is the next_cursor of the previous page.
	Cursor string `json:"cursor,omitempty"`
	// Limit is 1 to 64, default 50.
	Limit int `json:"limit,omitempty"`
}

// ListResponse is one page of item metadata in URI order. Items carry no body
// or snippet. Titles and descriptions are knowledge text: untrusted data.
type ListResponse struct {
	ReleaseSHA       string      `json:"release_sha"`
	ReleaseID        string      `json:"release_id,omitempty"`
	ReleaseSessionID string      `json:"release_session_id"`
	Items            []index.Hit `json:"items"`
	NextCursor       string      `json:"next_cursor,omitempty"`
	// Warnings carries no-active-release when nothing is published yet.
	Warnings []string `json:"warnings,omitempty"`
}

// List is knowledge_list: metadata of the approved items of the active
// release, through the same visibility statement as every other public read.
func (p *Public) List(ctx context.Context, workspace string, req ListRequest) (ListResponse, error) {
	page, err := p.svc.Published().List(ctx, workspace, req.Type, req.Cursor, req.Limit)
	if errors.Is(err, index.ErrInvalidList) {
		return ListResponse{}, &InvalidError{Field: "list request"}
	}
	if err != nil {
		return ListResponse{}, fmt.Errorf("list knowledge: %w", err)
	}
	resp := ListResponse{ReleaseSHA: page.Release.SHA, ReleaseID: page.Release.ID, ReleaseSessionID: page.Release.SessionID,
		Items: page.Items, NextCursor: page.NextCursor}
	if resp.ReleaseSHA == "" {
		resp.Warnings = []string{WarningNoRelease}
	}
	return resp, nil
}
