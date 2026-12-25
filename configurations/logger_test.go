package configurations

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// TestSetupLoggerWithLevel checks the level, and that stderr gets JSON when it is not a terminal.
func TestSetupLoggerWithLevel(t *testing.T) {
	tests := map[string]zerolog.Level{
		"trace":   zerolog.TraceLevel,
		"debug":   zerolog.DebugLevel,
		"info":    zerolog.InfoLevel,
		"warn":    zerolog.WarnLevel,
		"error":   zerolog.ErrorLevel,
		"fatal":   zerolog.InfoLevel, // not accepted, it would hide errors
		" DEBUG ": zerolog.DebugLevel,
		"unknown": zerolog.InfoLevel,
	}
	for level, want := range tests {
		t.Run(level, func(t *testing.T) {
			stderr := redirectStderr(t)
			SetupLoggerWithLevel(level)
			if got := zerolog.GlobalLevel(); got != want {
				t.Errorf("level = %s, want %s", got, want)
			}

			log.WithLevel(want).Msg("hello")
			line, err := os.ReadFile(stderr)
			if err != nil {
				t.Fatal(err)
			}
			var entry map[string]any
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatalf("log line %q is not JSON: %v", line, err)
			}
			if entry["message"] != "hello" || entry["level"] != want.String() || entry["time"] == nil {
				t.Errorf("unexpected log entry %s", line)
			}
		})
	}
}

// redirectStderr points os.Stderr to a file and returns its path. Stderr and the
// global logger are restored when the test ends.
func redirectStderr(t *testing.T) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	stderr, logger, level := os.Stderr, log.Logger, zerolog.GlobalLevel()
	t.Cleanup(func() {
		os.Stderr, log.Logger = stderr, logger
		zerolog.SetGlobalLevel(level)
		_ = file.Close()
	})
	os.Stderr = file
	return file.Name()
}

// TestNewLogger_Terminal checks that a terminal gets readable text with a timestamp.
func TestNewLogger_Terminal(t *testing.T) {
	var output bytes.Buffer
	logger := newLogger(&output, true)
	logger.Info().Msg("hello")
	line := output.String()
	if !strings.Contains(line, "hello") || strings.Contains(line, "{") || strings.Contains(line, "<nil>") {
		t.Errorf("unexpected terminal output %q", line)
	}
}
