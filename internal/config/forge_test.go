package config

import (
	"testing"
	"time"
)

func TestLoadForgeDefaultsAndOverrides(t *testing.T) {
	got, err := LoadForge(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxTreeNodes != 50_000 || got.MaxTreeBytes != 512<<20 || got.MaxFileBytes != 1<<20 || got.DisableTarball ||
		got.MaxRetries != 3 || got.MaxRetryWait != time.Minute || got.BlobConcurrency != 8 || got.Timeout != 30*time.Second {
		t.Fatalf("defaults = %+v", got)
	}
	env := map[string]string{
		"AKF_FORGE_MAX_TREE_NODES":   "200000",
		"AKF_FORGE_MAX_TREE_BYTES":   "1073741824",
		"AKF_FORGE_MAX_FILE_BYTES":   "2097152",
		"AKF_FORGE_TARBALL":          "false",
		"AKF_FORGE_BLOB_CONCURRENCY": "16",
		"AKF_GITHUB_MAX_RETRIES":     "0",
		"AKF_GITHUB_MAX_RETRY_WAIT":  "5m",
		"AKF_GITHUB_TIMEOUT":         "45s",
	}
	got, err = LoadForge(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxTreeNodes != 200000 || got.MaxTreeBytes != 1<<30 || got.MaxFileBytes != 2<<20 || !got.DisableTarball ||
		got.BlobConcurrency != 16 || got.MaxRetries != 0 || !got.RetriesDisabled || got.MaxRetryWait != 5*time.Minute || got.Timeout != 45*time.Second {
		t.Fatalf("overrides = %+v", got)
	}
}

func TestLoadForgeRejectsInvalidValues(t *testing.T) {
	for name, value := range map[string]string{
		"AKF_FORGE_MAX_TREE_NODES":  "-1",
		"AKF_FORGE_MAX_TREE_BYTES":  "99999999999999",
		"AKF_FORGE_MAX_FILE_BYTES":  "16777216",
		"AKF_FORGE_TARBALL":         "maybe",
		"AKF_GITHUB_MAX_RETRIES":    "11",
		"AKF_GITHUB_MAX_RETRY_WAIT": "2h",
		"AKF_FORGE_TARBALL_TIMEOUT": "nope",
		"AKF_GITHUB_TIMEOUT":        "30",
	} {
		if _, err := LoadForge(func(k string) string {
			if k == name {
				return value
			}
			return ""
		}); err == nil {
			t.Errorf("%s=%s accepted", name, value)
		}
	}
}

func TestForgeNormalizedClampsHandBuiltValues(t *testing.T) {
	got := Forge{MaxTreeNodes: 1 << 30, MaxFileBytes: 1 << 30, MaxRetries: 99}.Normalized()
	if got.MaxTreeNodes != ForgeMaxTreeNodes || got.MaxFileBytes != ForgeMaxFileBytes || got.MaxRetries != ForgeMaxRetries {
		t.Fatalf("clamped = %+v", got)
	}
}
