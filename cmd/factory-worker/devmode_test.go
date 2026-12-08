package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// The AKF_DEV notice survives the most restrictive AKF_LOG_LEVEL.
func TestDevModeNoticeSurvivesErrorLevel(t *testing.T) {
	var buf bytes.Buffer
	logDevMode(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	if !strings.Contains(buf.String(), "AKF_DEV is enabled") {
		t.Fatalf("notice hidden at error level: %q", buf.String())
	}
}
