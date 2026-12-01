package publish

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVerifyNoBypass(t *testing.T) {
	protected := []map[string]any{
		{"type": "pull_request", "ruleset_id": 7},
		{"type": "non_fast_forward", "ruleset_id": 7},
		{"type": "deletion", "ruleset_id": 7},
	}
	cases := []struct {
		name    string
		rules   any
		ruleset int
		bypass  string
		missing bool
	}{
		{"protected", protected, http.StatusOK, "never", false},
		{"missing pull request", []map[string]any{{"type": "non_fast_forward", "ruleset_id": 7}}, http.StatusOK, "never", true},
		{"missing non fast forward", []map[string]any{{"type": "pull_request", "ruleset_id": 7}}, http.StatusOK, "never", true},
		{"bypass always", protected, http.StatusOK, "always", true},
		{"ruleset missing", protected, http.StatusNotFound, "never", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/rules/branches/main"):
					_ = json.NewEncoder(w).Encode(tc.rules)
				case strings.HasSuffix(r.URL.Path, "/rulesets/7"):
					w.WriteHeader(tc.ruleset)
					if tc.ruleset == http.StatusOK {
						_ = json.NewEncoder(w).Encode(map[string]any{"current_user_can_bypass": tc.bypass})
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			gh := &GitHub{BaseURL: srv.URL, Owner: "acme", Repo: "knowledge", Token: "token", HTTP: srv.Client()}
			err := gh.VerifyNoBypass(context.Background())
			if tc.missing {
				if !errors.Is(err, ErrUnprotected) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
