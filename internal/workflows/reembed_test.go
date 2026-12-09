package workflows

import (
	"context"
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workspace"
	"go.temporal.io/sdk/temporal"
)

func TestEmbedBatchRefusesAnotherWorkspace(t *testing.T) {
	a := &ReembedActivities{BoundWorkspace: "banking-demo"}
	_, err := a.EmbedBatch(t.Context(), ReembedInput{WorkspaceID: "other-demo"})
	var app *temporal.ApplicationError
	if !errors.As(err, &app) || app.Type() != "workspace_refused" || !errors.Is(err, workspace.ErrRefused) {
		t.Fatalf("%v", err)
	}
	progress, err := a.EmbedBatch(t.Context(), ReembedInput{WorkspaceID: "banking-demo"})
	if err != nil || !progress.Done {
		t.Fatalf("%+v %v", progress, err)
	}
}

func TestReembedErrorKeepsDetailOutOfHistory(t *testing.T) {
	cases := []struct {
		err       error
		kind      string
		retryable bool
	}{
		{retrieval.ErrNotApproved, "embeddings-config", false},
		{&retrieval.VectorError{Reason: "misconfigured"}, "embeddings-config", false},
		{&retrieval.VectorError{Reason: "provider-error"}, "retryable", true},
		{errors.New("pgx: connection refused to db.internal"), "retryable", true},
	}
	for _, c := range cases {
		var app *temporal.ApplicationError
		got := reembedError(c.err)
		if !errors.As(got, &app) || app.Type() != c.kind || app.NonRetryable() == c.retryable || app.Unwrap() != nil {
			t.Fatalf("%v: %v", c.err, got)
		}
	}
	if err := reembedError(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
