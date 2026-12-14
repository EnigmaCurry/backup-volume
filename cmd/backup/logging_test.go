package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestLogLevelFromEnv(t *testing.T) {
	tests := map[string]slog.Level{
		"":         slog.LevelInfo,
		"info":     slog.LevelInfo,
		"DEBUG":    slog.LevelDebug,
		"warn":     slog.LevelWarn,
		"warning":  slog.LevelWarn,
		"error":    slog.LevelError,
		"nonsense": slog.LevelInfo,
	}
	for value, want := range tests {
		t.Setenv("BACKUP_LOG_LEVEL", value)
		if got := logLevelFromEnv(); got != want {
			t.Errorf("BACKUP_LOG_LEVEL=%q: got %v, want %v", value, got, want)
		}
	}
}

func TestNewLoggerRespectsLevel(t *testing.T) {
	var out bytes.Buffer
	t.Setenv("BACKUP_LOG_LEVEL", "warn")
	logger := newLogger(&out)
	logger.Info("should not appear")
	logger.Warn("should appear")

	if strings.Contains(out.String(), "should not appear") {
		t.Errorf("info log was emitted at warn level: %s", out.String())
	}
	if !strings.Contains(out.String(), "should appear") {
		t.Errorf("warn log was not emitted: %s", out.String())
	}
}

func TestArchiveProgressLogsPeriodically(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	progress := newArchiveProgress(logger, 3)
	progress.lastLog = time.Now().Add(-archiveProgressInterval - time.Second)
	progress.fileDone()
	progress.addBytes(1024 * 1024)

	if !strings.Contains(out.String(), "Archive progress") {
		t.Fatalf("expected an archive progress log, got: %s", out.String())
	}
	if !strings.Contains(out.String(), "files=1/3") {
		t.Errorf("expected the file count in the progress log, got: %s", out.String())
	}
}
