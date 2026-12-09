package gaps_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/jackc/pgx/v5"
)

// A suggested edit is stored with the gap: a status read, a list and an
// idempotent replay all return it, so the curator that loads the gap sees it.
func TestSuggestedEditIsPersisted(t *testing.T) {
	_, svc, ws := newStatusWorkspace(t)
	ctx := t.Context()
	alice := auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"}
	report := reportIn(ws, "suggest")
	edit := domain.SuggestedEdit{Path: "concepts/dedupe.md", Old: "key is `id`", New: "key is `eventId`"}
	report.Suggested = &edit
	first, err := svc.ReportAs(ctx, report, "", alice)
	if err != nil {
		t.Fatal(err)
	}
	if first.Report.Suggested == nil || *first.Report.Suggested != edit {
		t.Fatalf("first response %+v", first.Report.Suggested)
	}
	replay, err := svc.ReportAs(ctx, report, "", alice)
	if err != nil || replay.ID != first.ID {
		t.Fatalf("replay %+v %v", replay, err)
	}
	if replay.Report.Suggested == nil || *replay.Report.Suggested != edit {
		t.Fatalf("idempotent replay lost the edit: %+v", replay.Report.Suggested)
	}
	status, err := svc.Status(ctx, ws, first.ID)
	if err != nil || status.Report.Suggested == nil || *status.Report.Suggested != edit {
		t.Fatalf("status %+v %v", status.Report.Suggested, err)
	}
	// A gap without an edit reads back without one.
	plain, err := svc.ReportAs(ctx, reportIn(ws, "plain"), "", alice)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := svc.Status(ctx, ws, plain.ID); err != nil || got.Report.Suggested != nil {
		t.Fatalf("plain gap %+v %v", got.Report.Suggested, err)
	}
}

// A secret in a suggested edit rejects the report like a secret in any other
// field, and an oversized edit is refused by shape validation.
func TestSuggestedEditIsScannedAndBounded(t *testing.T) {
	_, svc, ws := newStatusWorkspace(t)
	ctx := t.Context()
	alice := auth.Principal{WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "alice"}
	for name, edit := range map[string]domain.SuggestedEdit{
		"new":  {Path: "concepts/a.md", New: "use AKIAIOSFODNN7EXAMPLE to connect"},
		"old":  {Path: "concepts/a.md", Old: "ghp_" + strings.Repeat("a", 36), New: "x"},
		"path": {Path: "concepts/AKIAIOSFODNN7EXAMPLE.md", New: "x"},
	} {
		report := reportIn(ws, "secret-"+name)
		report.Suggested = &edit
		if _, err := svc.ReportAs(ctx, report, "", alice); !errors.Is(err, gaps.ErrSecret) {
			t.Fatalf("%s: secret in suggested edit: %v", name, err)
		}
	}
	for field, edit := range map[string]domain.SuggestedEdit{
		"suggested_edit.path": {Path: strings.Repeat("p", domain.MaxSuggestedPath+1), New: "x"},
		"suggested_edit.old":  {Path: "a.md", Old: strings.Repeat("o", domain.MaxSuggestedText+1), New: "x"},
		"suggested_edit.new":  {Path: "a.md", New: strings.Repeat("n", domain.MaxSuggestedText+1)},
	} {
		report := reportIn(ws, "long-"+field)
		report.Suggested = &edit
		var invalid *domain.ReportError
		if _, err := svc.ReportAs(ctx, report, "", alice); !errors.As(err, &invalid) || invalid.Field != field || invalid.Reason != domain.ReasonTooLong {
			t.Fatalf("%s: %v", field, err)
		}
	}
	for field, edit := range map[string]domain.SuggestedEdit{
		"suggested_edit.path": {New: "x"},
		"suggested_edit.new":  {Path: "a.md"},
	} {
		report := reportIn(ws, "empty-"+field)
		report.Suggested = &edit
		var invalid *domain.ReportError
		if _, err := svc.ReportAs(ctx, report, "", alice); !errors.As(err, &invalid) || invalid.Field != field || invalid.Reason != domain.ReasonRequired {
			t.Fatalf("%s: %v", field, err)
		}
	}
}

// query_logs rows are append-only for the runtime role: UPDATE is refused
// while INSERT and DELETE (retention, erasure) still work.
func TestQueryLogsRefuseUpdate(t *testing.T) {
	_, svc, ws := newStatusWorkspace(t)
	ctx := t.Context()
	err := svc.DB.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO query_logs(id,workspace_id,query_redacted,result_count,actor) VALUES (gen_random_uuid(),$1,'q',1,'alice')`, ws)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	err = svc.DB.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE query_logs SET actor='mallory' WHERE workspace_id=$1`, ws)
		return err
	})
	if err == nil {
		t.Fatal("the runtime role rewrote a read attribution row")
	}
	err = svc.DB.WithWorkspace(ctx, ws, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM query_logs WHERE workspace_id=$1`, ws)
		if err == nil && tag.RowsAffected() != 1 {
			return errors.New("delete removed no row")
		}
		return err
	})
	if err != nil {
		t.Fatalf("retention delete: %v", err)
	}
}
