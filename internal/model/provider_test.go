package model_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
)

var _ curator.Completer = (*model.OpenAI)(nil)

func completion(text string) []byte {
	raw, _ := json.Marshal(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": text}}},
		"usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 5}})
	return raw
}

// 28-E: provider failures reach the curator as typed, classifiable errors.
func Test28EStatusErrorsAreTyped(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusUnauthorized} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		p := &model.OpenAI{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
		_, err := p.Complete(context.Background(), model.Request{System: "s", User: "u"})
		srv.Close()
		var pe curator.ProviderError
		if !errors.As(err, &pe) || pe.ProviderStatus() != status {
			t.Fatalf("status %d: %v", status, err)
		}
	}
}

func Test28EAdapterRefusesUnsafeRequests(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(completion("{}"))
	}))
	t.Cleanup(srv.Close)
	ctx := context.Background()
	p := &model.OpenAI{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
	if _, err := p.Complete(ctx, model.Request{System: "s", User: "token = ghp_abcdefghijklmnopqrstuvwxyz0123456789"}); !errors.Is(err, model.ErrRefused) {
		t.Fatalf("secret prompt: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("a prompt with a secret was sent")
	}
	for _, base := range []string{"http://models.example.com/v1", "ftp://models.example.com", "not a url", "https://"} {
		bad := &model.OpenAI{BaseURL: base, APIKey: "k", Model: "m"}
		if _, err := bad.Complete(ctx, model.Request{System: "s", User: "u"}); !errors.Is(err, model.ErrRefused) {
			t.Fatalf("%s: %v", base, err)
		}
	}
	if _, err := (&model.OpenAI{BaseURL: srv.URL}).Complete(ctx, model.Request{System: "s", User: "u"}); err == nil {
		t.Fatal("a missing key was accepted")
	}
}

func Test28EAdapterDoesNotFollowRedirectsWithTheCredential(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		_, _ = w.Write(completion("{}"))
	}))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/chat/completions", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)
	p := &model.OpenAI{BaseURL: redirector.URL, APIKey: "secret-key", Model: "m"}
	_, err := p.Complete(context.Background(), model.Request{System: "s", User: "u"})
	var pe curator.ProviderError
	if !errors.As(err, &pe) || pe.ProviderStatus() != http.StatusTemporaryRedirect || leaked.Load() != 0 {
		t.Fatalf("redirect err=%v leaked=%d", err, leaked.Load())
	}
}

func Test28EAdapterHonoursTheReservedOutputCap(t *testing.T) {
	var sent map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		_, _ = w.Write(completion("{}"))
	}))
	t.Cleanup(srv.Close)
	p := &model.OpenAI{BaseURL: srv.URL, APIKey: "k", Model: "m", HTTP: srv.Client()}
	if _, err := p.Complete(context.Background(), model.Request{System: "s", User: "u", MaxTokens: 6000}); err != nil {
		t.Fatal(err)
	}
	if sent["max_tokens"].(float64) != 6000 {
		t.Fatalf("max_tokens = %v: the adapter changed the cap the curator reserved", sent["max_tokens"])
	}
	if _, err := p.Complete(context.Background(), model.Request{System: "s", User: "u", MaxTokens: 90000}); err != nil {
		t.Fatal(err)
	}
	if sent["max_tokens"].(float64) != float64(curator.HardMaxOutputTokens) {
		t.Fatalf("max_tokens = %v", sent["max_tokens"])
	}
}

// 28-A and 28-E end to end through the HTTP adapter and a fake endpoint.
func Test28AAdapterDrivesTheCuratorThroughHTTP(t *testing.T) {
	policy := "# Policy\n\nStaff print the label using the `sscc_code` field.\n"
	doc := "---\ntype: Reference\ntitle: Labels\nstatus: stable\n---\n\n# Labels\n\nStaff print the label using the `label_code` field.\n"
	ev := curator.Evidence{ID: "policy", Location: "github://acme/ops/p.md", Revision: strings.Repeat("a", 40), Digest: curator.DigestOf(policy), Classification: "policy", Content: policy}
	var calls atomic.Int32
	replies := []string{
		`{"action":"read_evidence","args":{"id":"policy"}}`,
		`{"action":"propose_patch","args":{"decision":"update","base_sha":"s","base_tree_digest":"t","operations":[{"op":"replace","path":"runbooks/labels.md","old_digest":"` + curator.DigestOf(doc) +
			`","hunks":[{"old":"Staff print the label using the ` + "`label_code`" + ` field.","new":"Staff print the label using the ` + "`sscc_code`" + ` field."}],"claim_ids":["c1"]}],` +
			`"claims":[{"id":"c1","subject":"label","predicate":"uses","value":"sscc_code","scope":"workspace","evidence_spans":[{"snapshot_id":"policy","digest":"` + curator.DigestOf(policy) +
			`","quote":"Staff print the label using the ` + "`sscc_code`" + ` field."}]}],"risk":"low"}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(replies) {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(completion(replies[i]))
	}))
	t.Cleanup(srv.Close)
	backend := &memBackend{ev: ev, files: map[string]string{"runbooks/labels.md": doc}}
	c := &curator.Curator{Backend: backend, Ledger: curator.NewMemoryLedger(), Provider: &model.OpenAI{BaseURL: srv.URL, APIKey: "k", Model: "http-model", HTTP: srv.Client()},
		Policy: curator.ModelPolicy{Enabled: true, AllowDataTransfer: true}}
	dec, err := c.Investigate(context.Background(), curator.InvestigationContext{AttemptID: "a", WorkspaceID: "w", BaseReleaseID: "r", GapID: "g", PolicyVersion: "p",
		AllowedSourceIDs: []string{"policy"}})
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Actionable() || dec.Model != "http-model" || calls.Load() != 2 || dec.Budget.Tokens == 0 {
		t.Fatalf("decision %+v calls=%d", dec, calls.Load())
	}
	// With the endpoint down the curator abstains and proposes nothing.
	srv.Close()
	c2 := &curator.Curator{Backend: backend, Ledger: curator.NewMemoryLedger(), Provider: &model.OpenAI{BaseURL: srv.URL, APIKey: "k", Model: "m"},
		Policy: curator.ModelPolicy{Enabled: true, AllowDataTransfer: true}, Sleep: func(context.Context, time.Duration) error { return nil }}
	dec, err = c2.Investigate(context.Background(), curator.InvestigationContext{AttemptID: "a", WorkspaceID: "w", BaseReleaseID: "r", GapID: "g", PolicyVersion: "p",
		AllowedSourceIDs: []string{"policy"}})
	if err != nil || dec.Actionable() || dec.AbstainReason != curator.ReasonModelUnavailable {
		t.Fatalf("outage: %+v %v", dec, err)
	}
}

type memBackend struct {
	ev    curator.Evidence
	files map[string]string
}

func (b *memBackend) Gap(context.Context, curator.InvestigationContext) (curator.GapView, error) {
	return curator.GapView{ID: "g", Category: "stale-instruction", Summary: "label field", Observed: "o", Expected: "e"}, nil
}

func (b *memBackend) Base(context.Context, curator.InvestigationContext) (curator.BaseView, error) {
	return curator.BaseView{SHA: "s", TreeDigest: "t", Files: b.files}, nil
}

func (b *memBackend) Sources(context.Context, curator.InvestigationContext) ([]curator.SourceDescriptor, error) {
	return []curator.SourceDescriptor{{ID: b.ev.ID, Location: b.ev.Location, Revision: b.ev.Revision, Digest: b.ev.Digest, Classification: "policy", Trust: "authoritative", Scope: "workspace", Bytes: len(b.ev.Content)}}, nil
}

func (b *memBackend) Evidence(context.Context, curator.InvestigationContext, string) (curator.Evidence, error) {
	return b.ev, nil
}

func (b *memBackend) Experience(context.Context, curator.InvestigationContext, string) (curator.ExperienceView, error) {
	return curator.ExperienceView{}, curator.ErrNotFound
}

func (b *memBackend) Feedback(context.Context, curator.InvestigationContext, string) (curator.FeedbackView, error) {
	return curator.FeedbackView{}, curator.ErrNotFound
}

// Legacy output is accepted only through the span validators.
func Test28ELegacyProposeIsGroundedByQuotes(t *testing.T) {
	doc := "Staff print the label using the `label_code` field."
	policy := "Staff print the label using the `sscc_code` field.\n"
	ev := curator.Evidence{ID: "policy", Location: "l", Revision: strings.Repeat("a", 40), Digest: curator.DigestOf(policy), Classification: "policy", Content: policy}
	respond := func(newText string) *httptest.Server {
		content := `{"decision":"update","edits":[{"path":"runbooks/labels.md","old":"` + doc + `","new":"` + newText + `"}],"claims":[{"claim":"x","evidence_ids":["policy"]}]}`
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(completion(content)) }))
	}
	req := curator.Request{Files: map[string]string{"runbooks/labels.md": doc}, Evidence: []curator.Evidence{ev}}
	good := respond("Staff print the label using the `sscc_code` field.")
	t.Cleanup(good.Close)
	prop, err := model.Propose(context.Background(), &model.OpenAI{BaseURL: good.URL, APIKey: "k", Model: "m", HTTP: good.Client()}, req, 300)
	if err != nil || !curator.Structured(prop.Claims) {
		t.Fatalf("grounded legacy output: %+v %v", prop, err)
	}
	bad := respond("Staff print the label using the `sscc_code` field and skip scanning.")
	t.Cleanup(bad.Close)
	if _, err := model.Propose(context.Background(), &model.OpenAI{BaseURL: bad.URL, APIKey: "k", Model: "m", HTTP: bad.Client()}, req, 300); err == nil {
		t.Fatal("legacy output with an extra sentence was accepted")
	}
}
