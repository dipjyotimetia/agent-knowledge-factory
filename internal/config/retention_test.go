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

// The storage policy built from this section is tested in internal/runtime.
func TestRetentionConfig(t *testing.T) {
	cfg, err := loadRetention(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if r := cfg.Retention; !r.PruneReleases() || !r.PurgeEmbeddings() || r.KeepReleases != 0 {
		t.Fatalf("defaults = %+v", r)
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
	if r := cfg.Retention; r.PruneReleases() || !r.PurgeEmbeddings() || r.KeepReleases != 3 || r.Classes["query_logs"] != 14 {
		t.Fatalf("retention = %+v", r)
	}
	for _, bad := range []string{
		"retention:\n  classes:\n    audit_events: 1\n",
		"retention:\n  classes:\n    query_logs: -2\n",
		"retention:\n  classes:\n    query_logs: 3651\n",
		"retention:\n  keep_releases: -1\n",
		"retention:\n  keep_releases: 1001\n",
		"retention:\n  unknown: 1\n",
	} {
		if _, err := loadRetention(t, bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
