package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
)

func TestLogHandlerSelection(t *testing.T) {
	h, _ := logHandler(io.Discard, "json", "")
	if _, ok := h.(*slog.JSONHandler); !ok {
		t.Fatal("json should select the JSON handler")
	}
	for _, format := range []string{"", "text", "other"} {
		h, _ := logHandler(io.Discard, format, "")
		if _, ok := h.(*slog.TextHandler); !ok {
			t.Fatalf("%q should select the text handler", format)
		}
	}
}

func TestLogHandlerLevel(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		raw     string
		enabled slog.Level
		hidden  slog.Level
		ok      bool
	}{
		{"", slog.LevelInfo, slog.LevelDebug, true},
		{"debug", slog.LevelDebug, slog.LevelDebug - 1, true},
		{"INFO", slog.LevelInfo, slog.LevelDebug, true},
		{"warn", slog.LevelWarn, slog.LevelInfo, true},
		{"error", slog.LevelError, slog.LevelWarn, true},
		{"trace", slog.LevelInfo, slog.LevelDebug, false},
	}
	for _, c := range cases {
		h, ok := logHandler(io.Discard, "text", c.raw)
		if ok != c.ok {
			t.Fatalf("%q: ok = %v, want %v", c.raw, ok, c.ok)
		}
		if !h.Enabled(ctx, c.enabled) || h.Enabled(ctx, c.hidden) {
			t.Fatalf("%q: wrong level", c.raw)
		}
	}
}
