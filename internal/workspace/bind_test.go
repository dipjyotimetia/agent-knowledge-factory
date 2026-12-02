package workspace_test

import (
	"errors"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workspace"
)

func TestAllowsOnlyTheBoundWorkspace(t *testing.T) {
	if err := workspace.Allows("", "other"); err != nil {
		t.Fatal(err)
	}
	if err := workspace.Allows("banking-demo", "banking-demo"); err != nil {
		t.Fatal(err)
	}
	if err := workspace.Allows("banking-demo", "other"); !errors.Is(err, workspace.ErrRefused) {
		t.Fatalf("got %v", err)
	}
	if err := workspace.Allows("banking-demo", ""); !errors.Is(err, workspace.ErrRefused) {
		t.Fatalf("empty credential: %v", err)
	}
}
