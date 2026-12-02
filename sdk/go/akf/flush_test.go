package akf_test

import (
	"context"
	"encoding/json"
	"sync"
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
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = run.Flush(context.Background())
		}()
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
