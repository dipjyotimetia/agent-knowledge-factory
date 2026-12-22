package api_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/testutil/apicontract"
	"github.com/google/uuid"
)

type execRig struct {
	ws      string
	other   string
	handler http.Handler
	ids     []string
}

// newExecRig records two finished comparisons through the replay store and
// serves the read endpoints over the same database.
func newExecRig(t *testing.T, store bool) execRig {
	t.Helper()
	ctx := context.Background()
	admin, app := testutil.OpenMigrated(t)
	ws, other := "execapi-"+uuid.NewString(), "execapi-other-"+uuid.NewString()
	for _, id := range []string{ws, other} {
		if err := admin.CreateWorkspace(ctx, postgres.Workspace{ID: id, DisplayName: id}); err != nil {
			t.Fatal(err)
		}
	}
	az, err := auth.New([]config.Token{
		{Token: "agent", WorkspaceID: ws, Role: auth.RoleAgent, ActorID: "agent"},
		{Token: "curator", WorkspaceID: ws, Role: auth.RoleCurator, ActorID: "curator"},
		{Token: "reviewer", WorkspaceID: ws, Role: auth.RoleReviewer, ActorID: "reviewer"},
		{Token: "foreign", WorkspaceID: other, Role: auth.RoleCurator, ActorID: "curator2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ds, err := replay.LoadDataset(filepath.Join("..", "..", "examples", "banking", "tests", "execution-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	rig := execRig{ws: ws, other: other}
	st := replay.Store{DB: app, Workspace: ws}
	for _, key := range []string{"api-1", "api-2"} {
		h := replay.Harness{Runner: replay.FixtureRunner{}}
		req, err := h.Prepare(ds, replay.ReplayRequest{EvaluationID: key, ReleaseID: uuid.NewString()})
		if err != nil {
			t.Fatal(err)
		}
		spec := replay.ComparisonSpec{Request: req, Runner: replay.FixtureRunner{}.Identity(), CandidateKind: replay.CandidateRelease, Actor: "operator-1",
			Baseline: replay.ArmRef{Arm: replay.ArmBaseline, Empty: true}, Candidate: replay.ArmRef{Arm: replay.ArmCandidate, ReleaseID: req.ReleaseID}}
		c, err := st.Begin(ctx, ds, spec)
		if err != nil {
			t.Fatal(err)
		}
		h.Recorder = st.Recorder(c)
		rep, err := h.Run(ctx, ds, c.Spec.Request, replay.Side{Ref: spec.Baseline, Reader: replay.EmptyReader{}}, replay.Side{Ref: spec.Candidate, Reader: replay.EmptyReader{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Finish(ctx, c, rep, replay.Decide(rep, replay.DeterministicPolicy)); err != nil {
			t.Fatal(err)
		}
		rig.ids = append(rig.ids, c.ID)
	}
	deps := api.Deps{
		Logger: slog.New(slog.DiscardHandler),
		Authn:  az,
	}
	if store {
		deps.Replay = &st
	}
	srv := api.New(deps)
	rig.handler = apicontract.Wrap(t, srv.Handler())
	return rig
}

func (r execRig) get(t *testing.T, token, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// 35-G: the read endpoint is metadata only. It carries receipts, counts, rates,
// case ids and stable codes, and it carries no prompt, no knowledge text, no
// check parameter and no per-trial detail.
func Test35GExecutionEndpointIsMetadataOnly(t *testing.T) {
	r := newExecRig(t, true)
	code, body := r.get(t, "curator", "/v1/evaluations/executions")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var page struct {
		Items []struct {
			Receipt struct {
				ComparisonID  string `json:"comparison_id"`
				Outcome       string `json:"outcome"`
				DatasetDigest string `json:"dataset_digest"`
			} `json:"receipt"`
			Finished bool `json:"finished"`
		} `json:"executions"`
		Next string `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(body), &page); err != nil || len(page.Items) != 2 || !page.Items[0].Finished || page.Items[0].Receipt.DatasetDigest == "" {
		t.Fatalf("%v %s", err, body)
	}
	code, detail := r.get(t, "reviewer", "/v1/evaluations/executions/"+r.ids[0])
	if code != http.StatusOK || !strings.Contains(detail, r.ids[0]) || !strings.Contains(detail, `"per_case"`) {
		t.Fatalf("%d %s", code, detail)
	}
	for _, leak := range []string{"task_prompt", "Process the queued", "deduplicate", "success_checks", "equals", "expected_knowledge_refs", "purge_ledger", "\"results\"", "artifact_digest"} {
		if strings.Contains(body, leak) || strings.Contains(detail, leak) {
			t.Errorf("the endpoint exposed %q", leak)
		}
	}
	// Pagination is by a stable cursor, at most 100 a page.
	code, first := r.get(t, "curator", "/v1/evaluations/executions?limit=1")
	var one struct {
		Items []json.RawMessage `json:"executions"`
		Next  string            `json:"next_cursor"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(first), &one) != nil || len(one.Items) != 1 || one.Next == "" {
		t.Fatalf("%d %s", code, first)
	}
	if code, second := r.get(t, "curator", "/v1/evaluations/executions?limit=1&cursor="+one.Next); code != http.StatusOK || second == first {
		t.Fatalf("%d %s", code, second)
	}
	for _, bad := range []string{"limit=0", "limit=101", "limit=x", "cursor=nonsense"} {
		if code, _ := r.get(t, "curator", "/v1/evaluations/executions?"+bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
}

// 35-C and 35-F: an agent credential cannot read an evaluation, a caller of
// another workspace gets the answer for a missing object, an unauthenticated
// caller is refused, and without storage the route is unavailable.
func Test35CExecutionEndpointIsNotForAgentsOrOtherWorkspaces(t *testing.T) {
	r := newExecRig(t, true)
	if code, _ := r.get(t, "agent", "/v1/evaluations/executions"); code != http.StatusForbidden {
		t.Fatalf("agent list %d", code)
	}
	if code, _ := r.get(t, "agent", "/v1/evaluations/executions/"+r.ids[0]); code != http.StatusForbidden {
		t.Fatalf("agent show %d", code)
	}
	if code, _ := r.get(t, "", "/v1/evaluations/executions"); code != http.StatusUnauthorized {
		t.Fatalf("anonymous %d", code)
	}
	if code, body := r.get(t, "foreign", "/v1/evaluations/executions/"+r.ids[0]); code != http.StatusNotFound || strings.Contains(body, r.ids[0]) {
		t.Fatalf("another workspace %d %s", code, body)
	}
	if code, _ := r.get(t, "curator", "/v1/evaluations/executions/"+uuid.NewString()); code != http.StatusNotFound {
		t.Fatalf("missing %d", code)
	}
	if code, _ := r.get(t, "curator", "/v1/evaluations/executions/not-a-uuid"); code != http.StatusNotFound {
		t.Fatalf("malformed id %d", code)
	}
	if code, _ := r.get(t, "curator", "/v1/evaluations/executions?workspace_id=someone-else"); code != http.StatusForbidden {
		t.Fatalf("a request naming another workspace %d", code)
	}
	off := newExecRig(t, false)
	if code, body := off.get(t, "curator", "/v1/evaluations/executions"); code != http.StatusServiceUnavailable || !strings.Contains(body, "execution_replay_unavailable") {
		t.Fatalf("%d %s", code, body)
	}
}
