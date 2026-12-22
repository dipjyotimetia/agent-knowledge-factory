package akf_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// With experience ingestion off (the shipped default) a run still succeeds on
// both transports: its events are dropped once, without retries, and the run
// says so.
func TestWithRunSucceedsWhenExperienceIsDisabled(t *testing.T) {
	r := newRigWith(t, false)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := r.client(kind, r.wsA, nil)
			r.reset()
			var run *akf.Run
			err := c.WithRun(context.Background(), akf.RunOptions{TaskKind: "testing"}, func(ctx context.Context, rn *akf.Run) error {
				run = rn
				_, err := rn.Search(ctx, akf.SearchRequest{Query: "retail daily limit"})
				return err
			})
			if err != nil {
				t.Fatalf("WithRun = %v", err)
			}
			if !run.ExperienceDisabled() || run.Pending() != 0 {
				t.Fatalf("disabled=%v pending=%d", run.ExperienceDisabled(), run.Pending())
			}
			submits := 0
			for _, s := range r.requests() {
				if s.Path == "/v1/experience/events" || strings.Contains(s.Body, "experience_submit_events") {
					submits++
				}
			}
			if submits != 1 {
				t.Fatalf("event submissions = %d, want 1 (no retry)", submits)
			}
			_, err = c.SubmitEvents(context.Background(), []akf.Event{{ClientEventID: "x:0", RunID: "x", Type: akf.EventRunStarted}})
			var apiErr *akf.Error
			if !errors.Is(err, akf.ErrExperienceDisabled) || !errors.As(err, &apiErr) || apiErr.Retryable() {
				t.Fatalf("SubmitEvents = %v", err)
			}
		})
	}
}

// Rejections carry the same code, status, field and reason on both
// transports, and a malformed gap id is not found.
func TestGapErrorsAgreeAcrossTransports(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			c := r.client(kind, r.wsA, func(o *akf.Options) { o.MaxRetries = -1 })
			bad := gapReport("field-" + string(kind))
			bad.Summary = strings.Repeat("s", 501)
			_, err := c.ReportGap(ctx, bad)
			var apiErr *akf.Error
			if !errors.As(err, &apiErr) || apiErr.Code != "invalid_report" || apiErr.Status != 400 ||
				apiErr.Field != "summary" || apiErr.Reason != "too_long" || apiErr.Retryable() {
				t.Fatalf("too long = %+v", apiErr)
			}
			bad = gapReport("allowed-" + string(kind))
			bad.Severity = "not-a-severity"
			apiErr = nil
			if _, err := c.ReportGap(ctx, bad); !errors.As(err, &apiErr) || apiErr.Field != "severity" || !slices.Contains(apiErr.Allowed, "high") {
				t.Fatalf("invalid severity = %+v", apiErr)
			}
			if _, err := c.GapStatus(ctx, "not-a-uuid"); !errors.Is(err, akf.ErrNotFound) {
				t.Fatalf("malformed id = %v", err)
			}
			ok := gapReport("contradiction-" + string(kind))
			ok.Category = akf.CategoryContradiction
			if _, err := c.ReportGap(ctx, ok); err != nil {
				t.Fatalf("the contradiction category was refused: %v", err)
			}
		})
	}
}

// List and ListGaps page on both transports with the same content.
func TestListsOverBothTransports(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	ctx := context.Background()
	var lists [2]*akf.ListResponse
	for i, kind := range kinds {
		c := r.client(kind, r.wsA, nil)
		page, err := c.List(ctx, akf.ListRequest{})
		if err != nil || !page.UntrustedContent || page.Notice == "" || page.ReleaseSHA != "a1b2c3d" || len(page.Items) == 0 {
			t.Fatalf("%s list = %+v %v", kind, page, err)
		}
		for _, it := range page.Items {
			if it.Snippet != "" {
				t.Fatalf("a list item carried text: %+v", it)
			}
		}
		lists[i] = page
		for n := range 3 {
			if _, err := c.ReportGap(ctx, gapReport(string(kind)+"-list-"+string(rune('a'+n)))); err != nil {
				t.Fatal(err)
			}
		}
		first, err := c.ListGaps(ctx, akf.PageRequest{Limit: 2})
		if err != nil || len(first.Gaps) != 2 || first.NextCursor == "" || first.Gaps[0].CreatedAt.IsZero() {
			t.Fatalf("%s gaps page 1 = %+v %v", kind, first, err)
		}
		rest, err := c.ListGaps(ctx, akf.PageRequest{Cursor: first.NextCursor, Limit: 200})
		if err != nil || len(rest.Gaps) == 0 || rest.Gaps[0].ID == first.Gaps[1].ID {
			t.Fatalf("%s gaps page 2 = %+v %v", kind, rest, err)
		}
		if _, err := c.ListGaps(ctx, akf.PageRequest{Cursor: "junk"}); !errors.Is(err, akf.ErrInvalidRequest) {
			t.Fatalf("%s bad cursor = %v", kind, err)
		}
	}
	// Compare as data: nested key order may differ between transports.
	canon := func(v any) []byte {
		raw, _ := json.Marshal(v)
		var generic any
		_ = json.Unmarshal(raw, &generic)
		out, _ := json.Marshal(generic)
		return out
	}
	a, b := canon(lists[0]), canon(lists[1])
	if !bytes.Equal(a, b) {
		t.Fatalf("lists differ:\n%s\n%s", a, b)
	}
}

// The new list shapes decode strictly from both transports.
func TestListDTOsCoverServerResponses(t *testing.T) {
	r := newRig(t)
	r.reindex(r.wsA, "a1b2c3d", "10,000")
	strict := func(raw []byte, into any) {
		t.Helper()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(into); err != nil {
			t.Fatalf("%T: %v\n%s", into, err, raw)
		}
	}
	c := r.client(akf.KindREST, r.wsA, nil)
	if _, err := c.ReportGap(context.Background(), gapReport("dto-list")); err != nil {
		t.Fatal(err)
	}
	get := func(path string) []byte {
		req, _ := http.NewRequest(http.MethodGet, r.srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer rest-a")
		resp, err := r.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return buf.Bytes()
	}
	var list akf.ListResponse
	strict(get("/v1/knowledge"), &list)
	var page akf.GapPage
	strict(get("/v1/gaps?limit=1"), &page)

	token := r.iss.Token("agent-a", auth.Scopes()...)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: r.srv.URL + "/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearer{token: token, base: r.srv.Client().Transport}},
	}, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for name, into := range map[string]any{"knowledge_list": &list, "knowledge_list_gaps": &page} {
		out, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{"limit": 1}})
		if err != nil || out.IsError {
			t.Fatalf("%s: %v %v", name, err, out)
		}
		raw, _ := json.Marshal(out.StructuredContent)
		strict(raw, into)
	}
}
