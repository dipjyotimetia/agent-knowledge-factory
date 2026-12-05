package policy

import (
	"strings"
	"testing"
)

func TestScanSecrets(t *testing.T) {
	findings := ScanSecrets("observed", "the key is AKIAIOSFODNN7EXAMPLE and should not be stored")
	if len(findings) != 1 || findings[0].Rule != "aws-access-key" || findings[0].Field != "observed" {
		t.Fatalf("findings = %+v", findings)
	}
	if len(ScanSecrets("summary", "dedupe by eventId")) != 0 {
		t.Fatal("ordinary text was flagged")
	}
	if Redact("token=ghp_abcdefghijklmnopqrstuvwxyz") != "[redacted]" {
		t.Fatal("secret query was kept")
	}
	if Redact("dedupe by eventId") != "dedupe by eventId" {
		t.Fatal("ordinary query was redacted")
	}
}

func TestProviderTokenRules(t *testing.T) {
	repeat := func(prefix string, n int) string { return prefix + strings.Repeat("a", n) }
	cases := []struct {
		rule  string
		match string
		near  string
	}{
		{"github-app-token", "prefix " + repeat("ghs_", 36) + " suffix", "prefix " + repeat("ghs_", 35) + " suffix"},
		{"slack-token", "posted " + repeat("xoxb-", 12), "posted " + repeat("xoxb-", 9)},
		{"slack-webhook", "see https://hooks.slack.com/services/T00/B00/secret", "see https://hooks.slack.com/service/T00/B00/secret"},
		{"openai-key", "key " + repeat("sk-", 20), "key " + repeat("sk-", 19)},
		{"anthropic-key", "key " + repeat("sk-ant-", 20), "key " + repeat("sk-ant-", 19)},
		{"google-api-key", "key " + repeat("AIza", 35), "key " + repeat("AIza", 34)},
		{"stripe-key", "key " + repeat("sk_live_", 16), "key " + repeat("sk_live_", 15)},
		{"bearer-header", "Authorization: Bearer " + strings.Repeat("a", 16), "Authorization: Bearer " + strings.Repeat("a", 15)},
		{"notion-token", "tok " + repeat("ntn_", 40), "tok " + repeat("ntn_", 39)},
		{"gcp-service-account-key", `{"type": "service_account", "private_key": "-----BEGIN PRIVATE KEY-----\nMIIE`, `{"type": "service_account", "private_key": "redacted"}`},
		{"azure-storage-key", "AccountName=acct;AccountKey=" + strings.Repeat("a", 86) + "==;EndpointSuffix=core.windows.net", "AccountKey=" + strings.Repeat("a", 12)},
		{"atlassian-token", "token " + repeat("ATATT", 60), "token " + repeat("ATATT", 20)},
	}
	for _, tc := range cases {
		t.Run(tc.rule, func(t *testing.T) {
			found := false
			for _, finding := range ScanSecrets("field", tc.match) {
				if finding.Rule == tc.rule && finding.Field == "field" {
					found = true
				}
			}
			if !found {
				t.Fatalf("findings = %+v", ScanSecrets("field", tc.match))
			}
			for _, finding := range ScanSecrets("field", tc.near) {
				if finding.Rule == tc.rule {
					t.Fatalf("near-miss matched %s: %q", tc.rule, tc.near)
				}
			}
		})
	}
}

func TestDigestsAndIdentifiersAreNotSecrets(t *testing.T) {
	samples := []string{
		"commit " + strings.Repeat("ab", 20),
		"sha256:" + strings.Repeat("ab", 32),
		"id 6ba7b810-9dad-11d1-80b4-00c04fd430c8",
	}
	for _, sample := range samples {
		if findings := ScanSecrets("query", sample); len(findings) != 0 {
			t.Fatalf("%q findings = %+v", sample, findings)
		}
		if Redact(sample) != sample {
			t.Fatalf("%q was redacted", sample)
		}
	}
}
