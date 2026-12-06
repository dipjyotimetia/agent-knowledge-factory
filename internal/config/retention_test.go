package config

import (
	"os"
	"path/filepath"
	"testing"
)

func loadRetention(t *testing.T, body string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("workspace:\n  workspace_id: banking-demo\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path, func(string) string { return "" })
}

func TestRetentionConfig(t *testing.T) {
	cfg, err := loadRetention(t, "")
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Retention.Policy()
	if p.DisableReleasePruning || p.DisableEmbeddingPurge || p.KeepReleases != 0 {
		t.Fatalf("defaults = %+v", p)
	}
	cfg, err = loadRetention(t, `retention:
  classes:
    query_logs: 14
    operations: 60
  keep_releases: 3
  release_pruning: false
`)
	if err != nil {
		t.Fatal(err)
	}
	p = cfg.Retention.Policy()
	if !p.DisableReleasePruning || p.DisableEmbeddingPurge || p.KeepReleases != 3 || p.Days("query_logs", 30) != 14 || p.Days("traces", 30) != 30 {
		t.Fatalf("policy = %+v", p)
	}
	for _, bad := range []string{
		"retention:\n  classes:\n    audit_events: 1\n",
		"retention:\n  classes:\n    query_logs: -2\n",
		"retention:\n  keep_releases: -1\n",
		"retention:\n  unknown: 1\n",
	} {
		if _, err := loadRetention(t, bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
