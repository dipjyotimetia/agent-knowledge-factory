package main

import (
	"log/slog"
	"testing"
)

func TestLogHandlerSelection(t *testing.T) {
	if _, ok := logHandler("json").(*slog.JSONHandler); !ok {
		t.Fatal("json should select the JSON handler")
	}
	for _, format := range []string{"", "text", "other"} {
		if _, ok := logHandler(format).(*slog.TextHandler); !ok {
			t.Fatalf("%q should select the text handler", format)
		}
	}
}
