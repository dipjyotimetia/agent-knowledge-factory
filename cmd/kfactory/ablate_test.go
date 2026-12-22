package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The ablation command is an operator action, reads the active release by
// default, compares the three arms and records nothing.
func TestEvalAblateComparesStrategiesAndRecordsNothing(t *testing.T) {
	h := newReplayHarness(t, "operator:\n  actor_id: ops-alice\n")
	out, err := h.run("ablate", "--config", h.config, "--dataset", dataset, "--evaluation-id", "abl-cli-1", "--format", "json")
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var got struct {
		Mode     string `json:"mode"`
		Manifest struct {
			Request struct {
				ReleaseID string `json:"release_id"`
			} `json:"request"`
			Arms []struct {
				Name           string `json:"name"`
				MatchesServing bool   `json:"matches_serving"`
			} `json:"arms"`
		} `json:"manifest"`
		Arms        map[string]struct{ Pass int } `json:"arms"`
		Comparisons []struct {
			Baseline, Candidate string
			Keep                struct {
				Outcome string `json:"outcome"`
			} `json:"keep"`
		} `json:"comparisons"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if got.Mode != "deterministic" || got.Manifest.Request.ReleaseID != h.candidate || len(got.Manifest.Arms) != 3 ||
		got.Manifest.Arms[0].MatchesServing || !got.Manifest.Arms[1].MatchesServing || got.Manifest.Arms[2].MatchesServing {
		t.Fatalf("%+v", got.Manifest)
	}
	if got.Arms["none"].Pass != 4 || got.Arms["context"].Pass != 16 || got.Arms["graph"].Pass != 16 {
		t.Fatalf("arms %+v", got.Arms)
	}
	if len(got.Comparisons) != 2 || got.Comparisons[0].Candidate != "context" || got.Comparisons[0].Keep.Outcome != "keep" ||
		got.Comparisons[1].Candidate != "graph" || got.Comparisons[1].Baseline != "context" || got.Comparisons[1].Keep.Outcome != "human" {
		t.Fatalf("comparisons %+v", got.Comparisons)
	}
	// The stale release, two arms, as Markdown.
	out, err = h.run("ablate", "--config", h.config, "--dataset", dataset, "--release", h.baseline, "--strategies", "none,context", "--format", "markdown")
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, want := range []string{"Strategy ablation", "context vs none", "Limitations", "not measured (no model)"} {
		if !strings.Contains(out, want) {
			t.Errorf("markdown lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "graph vs") {
		t.Errorf("an arm that was not named was compared:\n%s", out)
	}
	var count int
	if err := h.app.WithWorkspace(context.Background(), h.ws, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM execution_comparisons WHERE workspace_id=$1) + (SELECT count(*) FROM execution_trials WHERE workspace_id=$1)`, h.ws).Scan(&count)
	}); err != nil || count != 0 {
		t.Fatalf("an ablation recorded %d rows (%v)", count, err)
	}
}

func TestEvalAblateRefusals(t *testing.T) {
	h := newReplayHarness(t, "operator:\n  actor_id: ops-alice\n")
	noOperator := newReplayHarness(t, "")
	if _, err := noOperator.run("ablate", "--config", noOperator.config, "--dataset", dataset); err == nil || !strings.Contains(err.Error(), "operator.actor_id") {
		t.Fatalf("without the operator: %v", err)
	}
	base := []string{"ablate", "--config", h.config, "--dataset", dataset}
	for name, tc := range map[string]struct {
		extra []string
		want  string
	}{
		"unknown strategy":       {[]string{"--strategies", "none,vector"}, "unknown strategy"},
		"one strategy":           {[]string{"--strategies", "context"}, "arms"},
		"repeated strategy":      {[]string{"--strategies", "context,context"}, "twice"},
		"unknown release":        {[]string{"--release", uuid.NewString()}, "not found"},
		"model without --live":   {[]string{"--runner", "model", "--repetitions", "3", "--max-model-calls", "1000"}, "--live"},
		"model without budget":   {[]string{"--runner", "model", "--live", "--repetitions", "3"}, "model calls"},
		"model budget too small": {[]string{"--runner", "model", "--live", "--repetitions", "3", "--max-model-calls", "575"}, "576"},
		"model one repetition":   {[]string{"--runner", "model", "--live", "--repetitions", "1", "--max-model-calls", "1000"}, "repetitions"},
		"budget without model":   {[]string{"--max-model-calls", "10"}, "only for --runner model"},
		"unknown runner":         {[]string{"--runner", "shell"}, "must be one of fixture, model"},
		"bad format":             {[]string{"--format", "xml"}, "must be one of markdown, json"},
		"bad seed":               {[]string{"--seed-policy", "random"}, "seed"},
	} {
		out, err := h.run(append(append([]string{}, base...), tc.extra...)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
}
