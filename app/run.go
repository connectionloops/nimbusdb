package app

import (
	"NimbusDb/configurations"
	"NimbusDb/version"
	"context"
	"fmt"
	"io"

	"github.com/rs/zerolog/log"
)

// Exit codes of the program.
const (
	// exitOK means the program did what it was asked to and stopped cleanly.
	exitOK = 0
	// exitFailure means it could not start, lost NATS for good or did not stop cleanly.
	exitFailure = 1
)

// Run is the whole program: it reads arguments and configuration, starts NimbusDb and
// keeps it running until ctx is cancelled or the NATS connection is closed for good.
//
// params:
//   - ctx: Cancel it to shut down gracefully (main cancels it on SIGINT and SIGTERM)
//   - args: Command-line arguments without the program name
//   - banner: Text printed to stdout before the server starts
//   - stdout: Where the banner and the version are printed
//
// return:
//   - int: The process exit code, 0 for a clean run
func Run(ctx context.Context, args []string, banner string, stdout io.Writer) int {
	// The configured log level is known only after loading the configuration.
	configurations.SetupLoggerWithLevel(configurations.DefaultLogLevel)

	// Parse command-line arguments
	parsed, err := configurations.ParseArguments(args)
	if err != nil {
		log.Error().Err(err).Msg("Failed to parse arguments")
		return exitFailure
	}
	if parsed.Help {
		// Usage is already printed by ParseArguments
		return exitOK
	}
	if parsed.Version {
		_, _ = fmt.Fprintf(stdout, "%s version: %s\n", configurations.AppName, version.GetFullVersion())
		return exitOK
	}
	if parsed.GetMode() == configurations.ModeDistributed {
		log.Error().Msg("Distributed mode is not supported yet, start with -mode single")
		return exitFailure
	}

	_, _ = fmt.Fprint(stdout, banner)
	log.Info().Msgf("Starting %s %s in %s mode...", configurations.AppName, version.GetVersion(), parsed.GetMode())

	// Load configuration
	cfg, err := configurations.Load(parsed.ConfigPath)
	if err != nil {
		log.Error().Err(err).Msg("Failed to load configuration")
		return exitFailure
	}
	configurations.SetupLoggerWithLevel(cfg.LogLevel)

	a, err := New(ctx, cfg, Options{})
	if err != nil {
		log.Error().Err(err).Msgf("Failed to start %s", configurations.AppName)
		return exitFailure
	}
	return a.serve(ctx)
}

// serve keeps a started App running until ctx is cancelled, then shuts it down.
// A NATS connection that closes while serving is fatal: the client library has given
// up, nothing would bring this instance back, and a restart by the supervisor is the
// only way to recover.
//
// return:
//   - int: The process exit code
func (a *App) serve(ctx context.Context) int {
	log.Info().Str("httpAddress", a.HTTPAddr()).Msgf("%s is running and accepting requests", configurations.AppName)

	code := exitOK
	select {
	case <-ctx.Done():
		log.Info().Msg("Shutting down...")
	case <-a.closed:
		log.Error().Msg("NATS connection was closed unexpectedly, shutting down")
		code = exitFailure
	}

	if err := a.Shutdown(); err != nil {
		log.Error().Err(err).Msg("Shutdown was not clean")
		return exitFailure
	}
	if code == exitOK {
		log.Info().Msg("Graceful shutdown complete. bye bye!")
	}
	return code
}
