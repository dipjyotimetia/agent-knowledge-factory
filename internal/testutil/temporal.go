package testutil

import (
	"os"
	"testing"
)

// TemporalAddress returns TEMPORAL_ADDRESS. When it is empty the test fails
// if AKF_REQUIRE_LIVE=1 and otherwise skips.
func TemporalAddress(t *testing.T) string {
	t.Helper()
	address := os.Getenv("TEMPORAL_ADDRESS")
	if address != "" {
		return address
	}
	if os.Getenv("AKF_REQUIRE_LIVE") == "1" {
		t.Fatal("TEMPORAL_ADDRESS is unset")
	}
	t.Skip("TEMPORAL_ADDRESS is unset")
	return ""
}
