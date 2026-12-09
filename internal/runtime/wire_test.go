package runtime

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// Numeric and boolean settings read at wiring fail at startup on a bad value
// instead of falling back to the default.
func TestEnvSettingsFailOnBadValues(t *testing.T) {
	if n, err := RetentionBatch(env(nil)); n != 0 || err != nil {
		t.Fatalf("unset batch = %d, %v", n, err)
	}
	if n, err := RetentionBatch(env(map[string]string{"AKF_RETENTION_BATCH": "250"})); n != 250 || err != nil {
		t.Fatalf("batch = %d, %v", n, err)
	}
	for _, bad := range []string{"0", "-3", "ten", "1.5"} {
		if _, err := RetentionBatch(env(map[string]string{"AKF_RETENTION_BATCH": bad})); err == nil || !strings.Contains(err.Error(), "AKF_RETENTION_BATCH") {
			t.Fatalf("batch %q accepted: %v", bad, err)
		}
	}
	if v, err := envBool(env(map[string]string{"AKF_ALLOW_URI_PREFIX_CHANGE": "1"}), "AKF_ALLOW_URI_PREFIX_CHANGE"); !v || err != nil {
		t.Fatalf("bool = %v, %v", v, err)
	}
	if v, err := envBool(env(nil), "AKF_ALLOW_URI_PREFIX_CHANGE"); v || err != nil {
		t.Fatalf("unset bool = %v, %v", v, err)
	}
	if _, err := envBool(env(map[string]string{"AKF_ALLOW_URI_PREFIX_CHANGE": "yes please"}), "AKF_ALLOW_URI_PREFIX_CHANGE"); err == nil {
		t.Fatal("bad bool accepted")
	}
}

func TestInvestigationStoreDigestsPolicy(t *testing.T) {
	cfg := config.Config{Workspace: config.Workspace{ID: "ws"}}
	a, err := InvestigationStore(cfg, nil)
	if err != nil || a.PolicyVersion == "" || a.Workspace != "ws" {
		t.Fatalf("store = %+v, %v", a, err)
	}
	cfg.Curation.MaxInvestigations = a.MaxConcurrent + 1
	b, err := InvestigationStore(cfg, nil)
	if err != nil || b.PolicyVersion == a.PolicyVersion {
		t.Fatalf("a curation change kept the policy version: %v", err)
	}
}

// Signal logs on the injected logger; the zero value uses slog.Default.
func TestReviewsLogger(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	if (reviews{logger: logger}).log() != logger {
		t.Fatal("injected logger ignored")
	}
	if (reviews{}).log() != slog.Default() {
		t.Fatal("zero reviews has no logger")
	}
}
