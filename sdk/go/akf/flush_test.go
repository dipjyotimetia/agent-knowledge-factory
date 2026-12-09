package akf_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akf"
)

// slowEvents is a backend whose SubmitEvents takes long enough for a second
// Flush to start while the first is still in flight.
type slowEvents struct {
	mu   sync.Mutex
	sent []string
}

func (b *slowEvents) Close() error { return nil }

func (b *slowEvents) Call(_ context.Context, op akf.Op, in, out any) error {
	if op != akf.OpSubmitEvents {
		return &akf.Error{Code: "invalid_request"}
	}
	time.Sleep(60 * time.Millisecond)
	raw, _ := json.Marshal(in)
	var batch struct {
		Events []struct {
			ClientEventID string `json:"client_event_id"`
		} `json:"events"`
	}
	_ = json.Unmarshal(raw, &batch)
	result := akf.EventsResult{BatchID: "b", Counts: map[string]int{}}
	b.mu.Lock()
	for i, e := range batch.Events {
		b.sent = append(b.sent, e.ClientEventID)
		result.Receipts = append(result.Receipts, akf.EventReceipt{Index: i, ClientEventID: e.ClientEventID, Status: akf.ReceiptAccepted})
		result.Counts[akf.ReceiptAccepted]++
	}
	b.mu.Unlock()
	res, _ := json.Marshal(result)
	return json.Unmarshal(res, out)
}

// Two Flush calls racing must not send a batch twice nor drop unsent events.
func TestConcurrentFlushSendsEachEventOnce(t *testing.T) {
	backend := &slowEvents{}
	c, err := akf.New(akf.Options{Backend: backend})
	if err != nil {
		t.Fatal(err)
	}
	var run *akf.Run
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- c.WithRun(context.Background(), akf.RunOptions{RunID: "flush-race"}, func(_ context.Context, r *akf.Run) error {
			run = r
			close(started)
			<-release
			return nil
		})
	}()
	<-started
	close(release)
	// WithRun's own final flush is now racing the explicit calls below.
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			_ = run.Flush(context.Background())
		})
	}
	wg.Wait()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if run.Pending() != 0 {
		t.Fatalf("pending = %d", run.Pending())
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	seen := map[string]int{}
	for _, id := range backend.sent {
		seen[id]++
	}
	if len(seen) != 2 {
		t.Fatalf("distinct events sent = %v, want run.started and run.completed", seen)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("event %s sent %d times", id, n)
		}
	}
}

// scriptedEvents answers each SubmitEvents batch with the function's result:
// a non-nil error fails the whole batch, otherwise the indexes in reject are
// rejected and the rest accepted.
type scriptedEvents struct {
	mu      sync.Mutex
	batches [][]string
	answer  func(batch int) (reject []int, err error)
}

func (b *scriptedEvents) Close() error { return nil }

func (b *scriptedEvents) Call(_ context.Context, op akf.Op, in, out any) error {
	if op != akf.OpSubmitEvents {
		return &akf.Error{Code: "invalid_request"}
	}
	raw, _ := json.Marshal(in)
	var req struct {
		Events []struct {
			ClientEventID string `json:"client_event_id"`
		} `json:"events"`
	}
	_ = json.Unmarshal(raw, &req)
	b.mu.Lock()
	n := len(b.batches)
	ids := make([]string, 0, len(req.Events))
	for _, e := range req.Events {
		ids = append(ids, e.ClientEventID)
	}
	b.batches = append(b.batches, ids)
	b.mu.Unlock()
	reject, err := b.answer(n)
	if err != nil {
		return err
	}
	result := akf.EventsResult{BatchID: "b", Counts: map[string]int{}}
	for i, id := range ids {
		status, reason := akf.ReceiptAccepted, ""
		for _, r := range reject {
			if r == i {
				status, reason = akf.ReceiptRejected, "invalid_value"
			}
		}
		result.Receipts = append(result.Receipts, akf.EventReceipt{Index: i, ClientEventID: id, Status: status, Reason: reason})
		result.Counts[status]++
	}
	res, _ := json.Marshal(result)
	return json.Unmarshal(res, out)
}

func runWithEvents(t *testing.T, backend akf.Backend, extra int) *akf.Run {
	t.Helper()
	c, err := akf.New(akf.Options{Backend: backend})
	if err != nil {
		t.Fatal(err)
	}
	var run *akf.Run
	_ = c.WithRun(context.Background(), akf.RunOptions{RunID: "flush-" + t.Name()}, func(_ context.Context, r *akf.Run) error {
		run = r
		for range extra {
			r.Tool("t", akf.OutcomeSuccess, time.Millisecond, "")
		}
		return nil
	})
	return run
}

// A rejection in the first batch does not stop later batches (run.completed
// included); all rejections come back in one error.
func TestFlushSendsEveryBatchAfterRejection(t *testing.T) {
	backend := &scriptedEvents{answer: func(int) ([]int, error) { return []int{0}, nil }}
	c, err := akf.New(akf.Options{Backend: backend})
	if err != nil {
		t.Fatal(err)
	}
	extra := akf.MaxEventsPerBatch + 10
	runErr := c.WithRun(context.Background(), akf.RunOptions{RunID: "flush-reject"}, func(_ context.Context, r *akf.Run) error {
		for range extra {
			r.Tool("t", akf.OutcomeSuccess, time.Millisecond, "")
		}
		return nil
	})
	rejected, ok := errors.AsType[*akf.EventsRejectedError](runErr)
	if !ok || len(rejected.Receipts) != 2 {
		t.Fatalf("WithRun error = %v, want one EventsRejectedError with 2 receipts", runErr)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.batches) != 2 {
		t.Fatalf("batches sent = %d, want 2", len(backend.batches))
	}
	last := backend.batches[1]
	if want := fmt.Sprintf("flush-reject:%d", extra+1); last[len(last)-1] != want {
		t.Fatalf("last event sent = %s, want run.completed %s", last[len(last)-1], want)
	}
}

// A batch refused as a whole with a non-retryable request error is dropped
// and counted, not resent on every later Flush; a retryable error keeps it.
func TestFlushDropsPoisonBatch(t *testing.T) {
	poison := &akf.Error{Code: "invalid_batch", Status: 400}
	backend := &scriptedEvents{answer: func(n int) ([]int, error) {
		if n == 0 {
			return nil, poison
		}
		return nil, nil
	}}
	run := runWithEvents(t, backend, 0)
	if run.Pending() != 0 || run.Dropped() != 2 {
		t.Fatalf("pending = %d dropped = %d, want 0 and 2", run.Pending(), run.Dropped())
	}
	if err := run.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(backend.batches) != 1 {
		t.Fatalf("batches sent = %d, want the poison batch sent once", len(backend.batches))
	}

	var up atomic.Bool
	busy := &scriptedEvents{answer: func(int) ([]int, error) {
		if !up.Load() {
			return nil, &akf.Error{Code: "store_unavailable", Status: 503}
		}
		return nil, nil
	}}
	run = runWithEvents(t, busy, 0)
	if run.Pending() != 2 || run.Dropped() != 0 {
		t.Fatalf("retryable: pending = %d dropped = %d, want 2 and 0", run.Pending(), run.Dropped())
	}
	up.Store(true)
	if err := run.Flush(context.Background()); err != nil || run.Pending() != 0 {
		t.Fatalf("retry flush: %v pending %d", err, run.Pending())
	}
}

// Pending events are bounded; run.completed is still recorded.
func TestPendingIsBounded(t *testing.T) {
	down := &scriptedEvents{answer: func(int) ([]int, error) {
		return nil, &akf.Error{Code: "store_unavailable", Status: 503}
	}}
	run := runWithEvents(t, down, akf.MaxPendingEvents+5)
	if run.Pending() != akf.MaxPendingEvents+1 {
		t.Fatalf("pending = %d, want %d", run.Pending(), akf.MaxPendingEvents+1)
	}
	if run.Dropped() != 6 {
		t.Fatalf("dropped = %d, want 6", run.Dropped())
	}
}
