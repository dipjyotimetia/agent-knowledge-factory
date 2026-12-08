package workflows

import (
	"errors"
	"testing"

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
