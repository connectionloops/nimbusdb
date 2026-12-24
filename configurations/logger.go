package configurations

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// SetupLoggerWithLevel configures the global logger, which writes to stderr: readable
// text when stderr is a terminal, JSON otherwise so that log collectors can parse it.
//
// params:
//   - level: The log level string (trace, debug, info, warn, error, fatal, panic).
//     If an invalid level is provided, defaults to info.
func SetupLoggerWithLevel(level string) {
	parsedLevel, err := parseLogLevel(level)
	if err != nil {
		parsedLevel = zerolog.InfoLevel
	}
	zerolog.SetGlobalLevel(parsedLevel)
	log.Logger = newLogger(os.Stderr, isatty.IsTerminal(os.Stderr.Fd()))
}

// newLogger creates a logger that writes readable text for a terminal and JSON otherwise.
func newLogger(output io.Writer, terminal bool) zerolog.Logger {
	if terminal {
		output = zerolog.ConsoleWriter{Out: output, TimeFormat: time.RFC3339}
	}
	return zerolog.New(output).With().Timestamp().Logger()
}

// parseLogLevel converts a log level name to a zerolog.Level, ignoring case and
// surrounding spaces. zerolog.ParseLevel is not used because it also accepts numbers.
func parseLogLevel(level string) (zerolog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case LogLevelTrace:
		return zerolog.TraceLevel, nil
	case LogLevelDebug:
		return zerolog.DebugLevel, nil
	case LogLevelInfo:
		return zerolog.InfoLevel, nil
	case LogLevelWarn:
		return zerolog.WarnLevel, nil
	case LogLevelError:
		return zerolog.ErrorLevel, nil
	case LogLevelFatal:
		return zerolog.FatalLevel, nil
	case LogLevelPanic:
		return zerolog.PanicLevel, nil
	default:
		return zerolog.NoLevel, fmt.Errorf(
			"logLevel must be one of trace, debug, info, warn, error, fatal, panic, got %q", level)
	}
}
