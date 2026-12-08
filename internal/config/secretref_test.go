package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
)

// Every outbound secret reference uses the one internal/secretref grammar.
// env: and file: are accepted where the field allows them, oauth: only for
// sources, and a literal secret nowhere.
func TestSecretReferencesShareOneGrammar(t *testing.T) {
	hook := func(secret string) string {
		return base + "notifications:\n  webhooks:\n    - name: a\n      url: https://hooks.example.com/x\n      secret: " + secret + "\n"
	}
	embed := func(ref string) string {
		return base + "embeddings:\n  provider: openai\n  base_url: https://emb.example.com/v1\n  model: m\n  dimensions: 8\n  data_policy: internal\n  allowed_hosts: [emb.example.com]\n  credential_ref: " + ref + "\n"
	}
	audit := func(ref string) string { return base + "audit:\n  hmac_key_ref: " + ref + "\n" }
	model := func(ref string) string { return base + "curation:\n  model:\n    credential_ref: " + ref + "\n" }
	pub := func(ref string) string { return base + "publication:\n  github:\n    private_key_ref: " + ref + "\n" }

	long := "env:" + strings.Repeat("A", 100) // notify used to allow 128 characters
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"notify env":        {hook("env:AKF_NOTIFY"), true},
		"notify file":       {hook("file:/run/secrets/notify"), true},
		"notify oauth":      {hook("oauth:NOTIFY"), false},
		"notify long name":  {hook(long), false},
		"notify relative":   {hook("file:secrets/notify"), false},
		"notify literal":    {hook("hunter2"), false},
		"embeddings env":    {embed("env:EMB_KEY"), true},
		"embeddings file":   {embed("file:/run/secrets/emb"), true},
		"embeddings oauth":  {embed("oauth:EMB"), false},
		"embeddings bad":    {embed("sk-literal"), false},
		"audit env":         {audit("env:AUDIT_KEY"), true},
		"audit file":        {audit("file:/run/secrets/audit"), true},
		"audit oauth":       {audit("oauth:AUDIT"), false},
		"audit unclean":     {audit("file:/run/../secrets"), false},
		"model env":         {model("env:MY_MODEL_KEY"), true},
		"model file":        {model("file:/run/secrets/model"), true},
		"model oauth":       {model("oauth:MODEL"), false},
		"model literal":     {model("sk-literal"), false},
		"github key env":    {pub("env:APP_KEY"), true},
		"github key file":   {pub("file:/run/secrets/app.pem"), true},
		"github key oauth":  {pub("oauth:APP"), false},
		"github key pasted": {pub("'-----BEGIN RSA PRIVATE KEY-----'"), false},
	} {
		_, err := loadYAML(t, tc.body)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("%s: accepted", name)
		}
		if err != nil && (strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "sk-literal") || strings.Contains(err.Error(), "BEGIN")) {
			t.Errorf("%s: error repeats the rejected value: %v", name, err)
		}
	}
}

func TestModelAPIKeyAndGitHubPrivateKeyResolve(t *testing.T) {
	env := func(m map[string]string) config.Lookup { return func(k string) string { return m[k] } }
	var none *config.ModelConfig
	if none.ModelCredentialRef() != "env:AKF_MODEL_API_KEY" {
		t.Fatal(none.ModelCredentialRef())
	}
	key, err := none.ModelAPIKey(env(map[string]string{"AKF_MODEL_API_KEY": "model-key\n"}))
	if err != nil || key.Reveal() != "model-key" {
		t.Fatalf("default model key: %v", err)
	}
	if _, err := none.ModelAPIKey(env(nil)); err == nil || !strings.Contains(err.Error(), "AKF_MODEL_API_KEY") {
		t.Fatalf("unset model key: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "model")
	if err := os.WriteFile(path, []byte("file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mc := &config.ModelConfig{CredentialRef: "file:" + path}
	if key, err := mc.ModelAPIKey(env(map[string]string{"AKF_MODEL_API_KEY": "ignored"})); err != nil || key.Reveal() != "file-key" {
		t.Fatalf("file model key: %v", err)
	}

	gh := config.PublicationGitHub{}
	if key, err := gh.PrivateKey(env(map[string]string{"GITHUB_APP_PRIVATE_KEY": "pem"})); err != nil || key.Reveal() != "pem" {
		t.Fatalf("default GitHub key: %v", err)
	}
	if _, err := gh.PrivateKey(env(nil)); err == nil || !strings.Contains(err.Error(), "GITHUB_APP_PRIVATE_KEY") {
		t.Fatalf("unset GitHub key: %v", err)
	}
	gh.PrivateKeyRef = "file:" + path
	if key, err := gh.PrivateKey(env(nil)); err != nil || key.Reveal() != "file-key" {
		t.Fatalf("file GitHub key: %v", err)
	}
}
