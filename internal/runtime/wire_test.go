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
	if n, err := positiveInt(env(nil), "AKF_PUBLICATION_MAX_ATTEMPTS"); n != 0 || err != nil {
		t.Fatalf("unset attempts = %d, %v", n, err)
	}
	if n, err := positiveInt(env(map[string]string{"AKF_PUBLICATION_MAX_ATTEMPTS": "250"}), "AKF_PUBLICATION_MAX_ATTEMPTS"); n != 250 || err != nil {
		t.Fatalf("attempts = %d, %v", n, err)
	}
	for _, bad := range []string{"0", "-3", "ten", "1.5"} {
		if _, err := positiveInt(env(map[string]string{"AKF_PUBLICATION_MAX_ATTEMPTS": bad}), "AKF_PUBLICATION_MAX_ATTEMPTS"); err == nil || !strings.Contains(err.Error(), "AKF_PUBLICATION_MAX_ATTEMPTS") {
			t.Fatalf("attempts %q accepted: %v", bad, err)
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
