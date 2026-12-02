package claims_test

import (
	"context"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/claims"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
)

func structuredPolicy(t *testing.T) lifecycle.Policy {
	t.Helper()
	p := lifecycle.Policy{Configured: true, Structured: true}
	if err := p.Prepare(); err != nil {
		t.Fatal(err)
	}
	return p
}

func byPredicate(got []claims.KnowledgeClaim) map[string]string {
	out := map[string]string{}
	for _, c := range got {
		out[c.Predicate] = c.Value
	}
	return out
}

func TestStructuredClaimsCoverLimitsStatusOwnerVersionAndRules(t *testing.T) {
	body := strings.Join([]string{
		"A batch is at most 25 events.",
		"The status is `OPEN`.",
		"Allowed values `red, amber, green`.",
		"Owned by `payments-team`.",
		"The version is `1.4.2`.",
		"Callers must retry with the same key.",
		"Workers must not delete the ledger.",
	}, " ")
	got, st := claims.Extract(item("kb://x/a", "ledger", body, ""), structuredPolicy(t))
	if st.RejectedSecret != 0 {
		t.Fatal(st)
	}
	vals := byPredicate(got)
	want := map[string]string{
		"numeric-limit": "25",
		"status":        "open",
		"enum":          "red, amber, green",
		"owner":         "payments-team",
		"version":       "1.4.2",
		"must":          "retry with the same key",
		"never":         "delete the ledger",
	}
	for predicate, value := range want {
		if vals[predicate] != value {
			t.Errorf("%s: got %q want %q (all %v)", predicate, vals[predicate], value, vals)
		}
	}
	plain := lifecycle.Policy{Configured: true}
	if err := plain.Prepare(); err != nil {
		t.Fatal(err)
	}
	if only, _ := claims.Extract(item("kb://x/a", "ledger", body, ""), plain); len(only) != 0 {
		t.Fatalf("structured claims ran without the flag: %+v", only)
	}
}

func TestStructuredStatusConflictAndSecretIsDropped(t *testing.T) {
	pol := structuredPolicy(t)
	got, _ := claims.Detect(extract(t, pol,
		item("kb://x/a", "ledger", "The status is `open`.", ""),
		item("kb://x/b", "ledger", "The status is `closed`.", "")))
	if len(got) != 1 || got[0].Predicate != "status" || got[0].Resolution != claims.ResolutionEscalated {
		t.Fatalf("%+v", got)
	}
	secret := "The status is `ghp_abcdefghijklmnopqrstuvwxyz0123456789`."
	claimsOut, st := claims.Extract(item("kb://x/c", "ledger", secret, ""), pol)
	if st.RejectedSecret == 0 || len(claimsOut) != 0 {
		t.Fatalf("secret claim kept: %+v %+v", claimsOut, st)
	}
}

type closeVec struct{}

func (closeVec) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range outTexts(texts) {
		if strings.Contains(text, "retry") {
			out[i] = []float32{1, 0}
			continue
		}
		out[i] = []float32{0, 1}
	}
	return out, nil
}

func outTexts(texts []string) []string { return texts }

func TestEmbeddingSimilarityEscalatesAndDoesNotReplaceDetect(t *testing.T) {
	pol := structuredPolicy(t)
	all := extract(t, pol,
		item("kb://x/a", "ledger", "Callers must retry with the same key.", ""),
		item("kb://x/b", "ledger", "Callers must not retry with the same key.", ""),
		item("kb://x/c", "billing", "The status is `open`.", ""))
	same, _ := claims.Detect(all)
	extra := claims.Similar(context.Background(), all, closeVec{}, 0.9)
	if len(same) != 0 {
		t.Fatalf("must and never are different predicates: %+v", same)
	}
	if len(extra) != 1 || extra[0].Reason != "embedding-similar" || extra[0].Resolution != claims.ResolutionEscalated || extra[0].Entity != "ledger" {
		t.Fatalf("%+v", extra)
	}
	if len(extra[0].Targets) != 0 {
		t.Fatal("similarity is not a correction")
	}
	if again := claims.Similar(context.Background(), all, nil, 0); again != nil {
		t.Fatal("nil vectorizer ran")
	}
}
