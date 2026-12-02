package testutil

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
)

var (
	temporalReady     sync.Once
	temporalReadyErr  error
	temporalReadyWait = 3 * time.Minute
)

// TemporalAddress returns TEMPORAL_ADDRESS. When it is empty the test fails
// if AKF_REQUIRE_LIVE=1 and otherwise skips. When it is set, the first call
// in the process waits until the server answers for the default namespace:
// temporalio/auto-setup accepts connections before it has registered the
// namespace, so a port probe alone races the first workflow start.
func TemporalAddress(t *testing.T) string {
	t.Helper()
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address == "" {
		if os.Getenv("AKF_REQUIRE_LIVE") == "1" {
			t.Fatal("TEMPORAL_ADDRESS is unset")
		}
		t.Skip("TEMPORAL_ADDRESS is unset")
		return ""
	}
	temporalReady.Do(func() { temporalReadyErr = waitForNamespace(address, "default", temporalReadyWait) })
	if temporalReadyErr != nil {
		t.Fatalf("temporal at %s is not ready: %v", address, temporalReadyErr)
	}
	return address
}

func waitForNamespace(address, namespace string, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var last error
	for {
		last = describeNamespace(ctx, address, namespace)
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("namespace %q after %s: %w", namespace, limit, last)
		case <-time.After(2 * time.Second):
		}
	}
}

func describeNamespace(ctx context.Context, address, namespace string) error {
	c, err := client.DialContext(ctx, client.Options{HostPort: address, Namespace: namespace})
	if err != nil {
		return err
	}
	defer c.Close()
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = c.WorkflowService().DescribeNamespace(callCtx, &workflowservice.DescribeNamespaceRequest{Namespace: namespace})
	return err
}
