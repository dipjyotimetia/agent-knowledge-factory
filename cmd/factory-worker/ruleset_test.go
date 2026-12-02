package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestVerifyForgeDevBypass(t *testing.T) {
	log := slog.New(slog.NewTextHandler(&strings.Builder{}, nil))
	ctx := context.Background()
	if err := verifyForge(ctx, log, nil, func(key string) string {
		if key == "AKF_REQUIRE_BRANCH_RULESET" {
			return "0"
		}
		return ""
	}, false); err == nil || !strings.Contains(err.Error(), "AKF_DEV") {
		t.Fatalf("dev bypass without AKF_DEV: %v", err)
	}
	if err := verifyForge(ctx, log, nil, func(key string) string {
		switch key {
		case "AKF_REQUIRE_BRANCH_RULESET":
			return "0"
		case "AKF_DEV":
			return "1"
		default:
			return ""
		}
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := verifyForge(ctx, log, nil, func(string) string { return "" }, false); err == nil || !strings.Contains(err.Error(), "GitHub") {
		t.Fatalf("missing forge: %v", err)
	}
}
