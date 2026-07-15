package main

import (
	"log/slog"
	"testing"
)

func TestConfiguredLogLevel(t *testing.T) {
	t.Setenv("DEBUG", "")
	if got := configuredLogLevel(); got != slog.LevelInfo {
		t.Fatalf("default log level = %v", got)
	}

	t.Setenv("DEBUG", "true")
	if got := configuredLogLevel(); got != slog.LevelDebug {
		t.Fatalf("debug log level = %v", got)
	}

	t.Setenv("DEBUG", "not-a-boolean")
	if got := configuredLogLevel(); got != slog.LevelInfo {
		t.Fatalf("invalid DEBUG log level = %v", got)
	}
}
