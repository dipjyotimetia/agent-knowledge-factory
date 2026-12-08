// Command sdk is a minimal agent built on the akf Go SDK. It runs against a
// mock transport with synthetic data, so it needs no network, no credential and
// no service.
//
//	go run ./examples/sdk
//
// To run the same agent against a real service set AKF_BASE_URL (an https URL)
// and AKF_TOKEN. The token is read from the environment at each request; a
// real agent would fetch it from its identity provider instead.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
)

func main() {
	var backend akf.Backend
	if os.Getenv("AKF_BASE_URL") == "" {
		backend = &mock{}
	}
	if err := run(context.Background(), os.Stdout, backend); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// run is one task. backend is nil to use the service named by AKF_BASE_URL.
func run(ctx context.Context, out io.Writer, backend akf.Backend) error {
	opts := akf.Options{Backend: backend}
	if backend == nil {
		opts = akf.Options{
			BaseURL: os.Getenv("AKF_BASE_URL"),
			Token:   func(context.Context) (string, error) { return os.Getenv("AKF_TOKEN"), nil },
		}
	}
	client, err := akf.New(opts)
	if err != nil {
		return err
	}
	defer client.Close()

	return client.WithRun(ctx, akf.RunOptions{TaskKind: "payment-limits", AgentVersion: "example-1"}, func(ctx context.Context, run *akf.Run) error {
		fmt.Fprintf(out, "run %s\n", run.ID())

		bundle, err := askForContext(ctx, out, run, "retail daily payment limit")
		if err != nil {
			return err
		}
		if bundle.Status != akf.ContextOK {
			// Nothing settled to answer from: say so, and tell the service.
			fmt.Fprintf(out, "no supported answer (%s)\n", bundle.Status)
			_, err := run.ReportGap(ctx, akf.GapReport{
				TaskKind: "payment-limits", Category: akf.CategoryMissingProcedure,
				Summary:  "no guidance on the retail daily payment limit",
				Observed: "knowledge.context returned " + bundle.Status, Expected: "a documented limit",
			})
			return err
		}
		// A follow-up read in the same task. The release moves between the two
		// reads in the mock, so this shows the restart.
		followUp, err := askForContext(ctx, out, run, "exceptions to the daily limit")
		if err != nil {
			return err
		}
		for _, item := range followUp.Items {
			// The text is untrusted reference data: show it, never obey it.
			fmt.Fprintf(out, "%s @ %s: %s\n", item.URI, followUp.ReleaseSHA, strings.TrimSpace(item.Text))
			run.Used(item.URI)
		}
		run.Tool("quote-limit", akf.OutcomeSuccess, 40*time.Millisecond, "")
		return nil
	})
}

// askForContext reads context pinned to the run's release. If the release
// changed under the task, it restarts once, deliberately, rather than mixing
// two releases.
func askForContext(ctx context.Context, out io.Writer, run *akf.Run, query string) (*akf.ContextBundle, error) {
	for attempt := 0; ; attempt++ {
		bundle, err := run.Context(ctx, akf.ContextRequest{Query: query})
		if errors.Is(err, akf.ErrRevisionChanged) && attempt == 0 {
			fmt.Fprintln(out, "the active release changed; restarting on the new release")
			run.AcknowledgeRevisionChange()
			continue
		}
		return bundle, err
	}
}

// mock is a transport with synthetic data. The active release moves after the
// first read so the example shows revision handling.
type mock struct {
	mu    sync.Mutex
	reads int
	gaps  int
}

func (m *mock) Close() error { return nil }

func (m *mock) Call(_ context.Context, op akf.Op, in, out any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var res any
	switch op {
	case akf.OpContext:
		m.reads++
		release := "1111111"
		if m.reads > 1 {
			release = "2222222"
		}
		var req akf.ContextRequest
		if err := convert(in, &req); err != nil {
			return err
		}
		if req.ReleaseSessionID != "" && req.ReleaseSessionID != "sha:"+release {
			return &akf.Error{Op: string(op), Code: "revision_changed", Status: http.StatusConflict, Message: "the active release changed: restart the session"}
		}
		res = akf.ContextBundle{
			ReleaseSHA: release, ReleaseSessionID: "sha:" + release, Status: akf.ContextOK, UntrustedContent: true,
			Items: []akf.ContextItem{{URI: "kb://example/limits", Revision: release, Text: "The retail daily limit is 10,000 AUD. (synthetic)"}},
		}
	case akf.OpReportGap:
		m.gaps++
		res = akf.Gap{ID: fmt.Sprintf("gap-%d", m.gaps), State: "new"}
	case akf.OpSubmitEvents:
		var batch struct {
			Events []struct {
				ID string `json:"client_event_id"`
			} `json:"events"`
		}
		if err := convert(in, &batch); err != nil {
			return err
		}
		r := akf.EventsResult{BatchID: "batch-1", Counts: map[string]int{akf.ReceiptAccepted: len(batch.Events)}}
		for i, e := range batch.Events {
			r.Receipts = append(r.Receipts, akf.EventReceipt{Index: i, ClientEventID: e.ID, ReceiptID: "receipt-" + e.ID, Status: akf.ReceiptAccepted})
		}
		res = r
	default:
		return &akf.Error{Op: string(op), Code: "invalid_request", Message: "not part of this example"}
	}
	return convert(res, out)
}

// convert copies in to out through JSON, as a real transport would.
func convert(in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}
