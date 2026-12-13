package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadPrivacyYAML(t *testing.T, body string, env map[string]string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path, func(k string) string { return env[k] })
}

func TestValidHostPattern(t *testing.T) {
	for _, ok := range []string{"api.openai.com", "*.openai.azure.com", "localhost", "llm-1.internal.example"} {
		if !ValidHostPattern(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "*", "*.com", "https://api.openai.com", "api.openai.com:443", "api.openai.com/v1", "API.openai.com",
		"10.0.0.1", "-a.example", "a..example", "*.localhost", "openai"} {
		if ValidHostPattern(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestHostAllowed(t *testing.T) {
	list := []string{"api.openai.com", "*.openai.azure.com"}
	for host, want := range map[string]bool{
		"api.openai.com": true, "API.OpenAI.com.": true, "acme.openai.azure.com": true,
		"openai.azure.com": false, "evil-api.openai.com": false, "api.openai.com.evil.example": false, "evilopenai.azure.com": false,
	} {
		if HostAllowed(host, list) != want {
			t.Errorf("%q: want %v", host, want)
		}
	}
}

func TestModelAllowedHostsRefuseStartup(t *testing.T) {
	base := "curation:\n  model:\n    enabled: true\n    allow_data_transfer: true\n    base_url: https://llm.acme.example/v1\n"
	if _, err := loadPrivacyYAML(t, base+"    allowed_hosts: [api.openai.com]\n", nil); err == nil || !strings.Contains(err.Error(), "allowed_hosts") {
		t.Fatalf("a model host outside the allowlist started: %v", err)
	}
	cfg, err := loadPrivacyYAML(t, base+"    allowed_hosts: [llm.acme.example]\n    allow_personal_data: true\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Curation.Model.AllowPersonalData {
		t.Fatal("allow_personal_data was not read")
	}
	// The environment override is checked too.
	if _, err := loadPrivacyYAML(t, base+"    allowed_hosts: [llm.acme.example]\n", map[string]string{"AKF_MODEL_BASE_URL": "https://other.example/v1"}); err == nil {
		t.Fatal("an overridden base url escaped the allowlist")
	}
	// The default endpoint is checked when no base url is set.
	if _, err := loadPrivacyYAML(t, "curation:\n  model:\n    enabled: true\n    allowed_hosts: [llm.acme.example]\n", nil); err == nil {
		t.Fatal("the default endpoint escaped the allowlist")
	}
	if _, err := loadPrivacyYAML(t, base+"    allowed_hosts: [\"https://llm.acme.example\"]\n", nil); err == nil {
		t.Fatal("a malformed allowlist entry was accepted")
	}
	cfg, err = loadPrivacyYAML(t, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Curation.Model.AllowPersonalData || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "curation.model.allowed_hosts") {
		t.Fatalf("defaults: personal=%v warnings=%v", cfg.Curation.Model.AllowPersonalData, cfg.Warnings)
	}
}

func TestEmbeddingAllowedHostsRefuseStartup(t *testing.T) {
	body := "embeddings:\n  provider: openai\n  base_url: https://emb.acme.example/v1\n  model: m\n  dimensions: 8\n  credential_ref: env:EMB_KEY\n  data_policy: internal\n"
	if _, err := loadPrivacyYAML(t, body+"  allowed_hosts: [api.openai.com]\n", nil); err == nil {
		t.Fatal("an embedding host outside the allowlist started")
	}
	cfg, err := loadPrivacyYAML(t, body+"  allowed_hosts: [\"*.acme.example\"]\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Embeddings.AllowPersonalData {
		t.Fatal("allow_personal_data defaults to true")
	}
	if _, err := loadPrivacyYAML(t, body+"  allowed_hosts: [\"*.acme.example\"]\n", map[string]string{"AKF_EMBEDDINGS_BASE_URL": "https://emb.other.example/v1"}); err == nil {
		t.Fatal("an overridden embedding base url escaped the allowlist")
	}
}

func TestModelProviderAndEffort(t *testing.T) {
	head := "curation:\n  model:\n    enabled: true\n    allow_data_transfer: true\n"
	cfg, err := loadPrivacyYAML(t, head+"    provider: anthropic\n    allowed_hosts: [api.anthropic.com]\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	mc := cfg.Curation.Model
	if mc.ModelProviderName() != ModelProviderAnthropic || mc.ModelEffort() != DefaultModelEffort || mc.ModelBaseURL(nil) != DefaultAnthropicBaseURL {
		t.Fatalf("provider=%s effort=%s base=%s", mc.ModelProviderName(), mc.ModelEffort(), mc.ModelBaseURL(nil))
	}
	cfg, err = loadPrivacyYAML(t, head+"    provider: anthropic\n    effort: xhigh\n", nil)
	if err != nil || cfg.Curation.Model.ModelEffort() != "xhigh" {
		t.Fatalf("effort: %v", err)
	}
	// The anthropic default host is checked against the allowlist too.
	if _, err := loadPrivacyYAML(t, head+"    provider: anthropic\n    allowed_hosts: [api.openai.com]\n", nil); err == nil {
		t.Fatal("the anthropic default endpoint escaped the allowlist")
	}
	for name, body := range map[string]string{
		"unknown-provider":      "    provider: gemini\n",
		"unknown-effort":        "    provider: anthropic\n    effort: extreme\n",
		"effort-without-claude": "    effort: high\n",
	} {
		if _, err := loadPrivacyYAML(t, head+body, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var unset *ModelConfig
	if unset.ModelProviderName() != ModelProviderOpenAI || (ModelConfig{}).ModelBaseURL(nil) != DefaultModelBaseURL {
		t.Fatal("the default provider changed")
	}
}
