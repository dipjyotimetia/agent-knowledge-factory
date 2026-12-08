package mcpserver_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/auth"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/gaps"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/mcpserver"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// failingStore is a Reporter whose gap store fails with err.
type failingStore struct {
	recorder
	err error
}

func (f *failingStore) ReportAs(context.Context, domain.GapReport, string, auth.Principal) (domain.Gap, error) {
	return domain.Gap{}, f.err
}

// A gap store failure is store_unavailable (retry) only when it is plausibly
// transient, as on HTTP; a permanent one is internal_error, and neither carries
// the store's error text.
func TestReportGapStoreFailureIsRetryableOnlyWhenTransient(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("insert: %w", &pgconn.PgError{Code: "40001", Message: "AKIA-serialize"}), "store_unavailable:"},
		{&pgconn.PgError{Code: "23514", Message: "AKIA-check"}, "internal_error:"},
		{errors.New("scan: AKIA-column"), "internal_error:"},
	} {
		store := &failingStore{recorder: recorder{Memory: gaps.NewMemory()}, err: tc.err}
		ctx := context.Background()
		server := mcpserver.New(mcpserver.Deps{WorkspaceID: "banking-demo", AgentID: "qe", ActorID: "actor-x", Reader: fakeReader{}, Retrieval: fakeReader{}, Gaps: store})
		left, right := mcp.NewInMemoryTransports()
		ss, err := server.Connect(ctx, left, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ss.Close() }()
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, right, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "knowledge.report_gap", Arguments: validReport("evt-store")})
		if err != nil || !res.IsError {
			t.Fatalf("%v: %v %+v", tc.err, err, res)
		}
		text := contentText(t, res)
		if !strings.HasPrefix(text, tc.want) || strings.Contains(text, "AKIA") {
			t.Fatalf("%v: %s", tc.err, text)
		}
	}
}
