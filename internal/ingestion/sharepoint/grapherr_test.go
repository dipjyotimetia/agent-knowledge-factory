package sharepoint

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

// A cancelled request stays a cancellation, a transport failure keeps its
// cause, and an oversized listing is a source failure, never a per-object
// rejection.
func TestGraphErr(t *testing.T) {
	transport := &safehttp.TransportError{Reason: "network"}
	if err := graphErr(0, context.Canceled); !errors.Is(err, context.Canceled) || errors.Is(err, ingestion.ErrUnavailable) {
		t.Fatalf("canceled: %v", err)
	}
	if err := graphErr(0, fmt.Errorf("do: %w", context.DeadlineExceeded)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
	if err := graphErr(0, transport); !errors.Is(err, ingestion.ErrUnavailable) || !errors.Is(err, transport) {
		t.Fatalf("transport: %v", err)
	}
	if err := graphErr(0, safehttp.ErrTooLarge); !errors.Is(err, ingestion.ErrUnavailable) || errors.Is(err, safehttp.ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	if err := objectErr(0, safehttp.ErrTooLarge); !errors.Is(err, ingestion.ErrContentRejected) {
		t.Fatalf("object too large: %v", err)
	}
}
