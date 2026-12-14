package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func profileEnv(m map[string]string) Lookup { return func(k string) string { return m[k] } }

func TestProfileParsingAndPreflightDefault(t *testing.T) {
	cfg, err := Load("", profileEnv(nil))
	if err != nil || cfg.Profile != "" || cfg.Database.Preflight {
		t.Fatalf("default = %q preflight=%v err=%v", cfg.Profile, cfg.Database.Preflight, err)
	}
	for _, p := range []string{"retrieval", "Factory "} {
		cfg, err := Load("", profileEnv(map[string]string{"AKF_PROFILE": p}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Profile == "" || !cfg.Database.Preflight {
			t.Fatalf("%q: profile=%q preflight=%v", p, cfg.Profile, cfg.Database.Preflight)
		}
	}
	// An explicit AKF_DB_PREFLIGHT=0 still wins over the profile's default.
	cfg, err = Load("", profileEnv(map[string]string{"AKF_PROFILE": "factory", "AKF_DB_PREFLIGHT": "0"}))
	if err != nil || cfg.Database.Preflight {
		t.Fatalf("explicit off = %v %v", cfg.Database.Preflight, err)
	}
	if _, err := Load("", profileEnv(map[string]string{"AKF_PROFILE": "serverless"})); err == nil || !strings.Contains(err.Error(), "AKF_PROFILE") {
		t.Fatalf("unknown profile err = %v", err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("profile: retrieval\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(path, profileEnv(nil)); err != nil || !cfg.RetrievalOnly() {
		t.Fatalf("file profile = %q %v", cfg.Profile, err)
	}
}

func TestValidateProfile(t *testing.T) {
	load := func(env map[string]string) Config {
		t.Helper()
		cfg, err := Load("", profileEnv(env))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	retrieval := map[string]string{"AKF_PROFILE": "retrieval"}
	if err := load(retrieval).ValidateProfile(profileEnv(retrieval)); err != nil {
		t.Fatalf("plain retrieval: %v", err)
	}
	for _, extra := range []string{"GITHUB_APP_ID", "GITHUB_APP_TOKEN", "GITHUB_APP_PRIVATE_KEY", "TEMPORAL_ADDRESS"} {
		env := map[string]string{"AKF_PROFILE": "retrieval", extra: "x:7233"}
		err := load(env).ValidateProfile(profileEnv(env))
		if err == nil || !strings.Contains(err.Error(), extra) {
			t.Errorf("retrieval with %s: %v", extra, err)
		}
		if err != nil && strings.Contains(err.Error(), "x:7233") {
			t.Errorf("error echoes a value: %v", err)
		}
	}
	factory := map[string]string{"AKF_PROFILE": "factory"}
	if err := load(factory).ValidateProfile(profileEnv(factory)); err == nil || !strings.Contains(err.Error(), "TEMPORAL_ADDRESS") {
		t.Fatalf("factory without temporal: %v", err)
	}
	factory["TEMPORAL_ADDRESS"] = "temporal:7233"
	if err := load(factory).ValidateProfile(profileEnv(factory)); err != nil {
		t.Fatalf("factory with temporal: %v", err)
	}
	// No profile: nothing is required or refused.
	none := map[string]string{"GITHUB_APP_ID": "1"}
	if err := load(none).ValidateProfile(profileEnv(none)); err != nil {
		t.Fatalf("no profile: %v", err)
	}
}

func TestRestoreInterlockBlocksAllServingProfiles(t *testing.T) {
	for _, profile := range []string{"", ProfileRetrieval, ProfileFactory} {
		for _, val := range []string{"1", "invalid"} {
			cfg := Config{Profile: profile, Dev: true}
			err := cfg.ValidateProfile(func(k string) string {
				if k == "AKF_RESTORE_MODE" {
					return val
				}
				return ""
			})
			if err == nil || !strings.Contains(err.Error(), "AKF_RESTORE_MODE") {
				t.Fatalf("profile %q setting %q must refuse startup: %v", profile, val, err)
			}
		}
	}
}
