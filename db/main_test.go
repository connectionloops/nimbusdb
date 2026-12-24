package db

import (
	"io"
	"os"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// TestMain keeps the log of the code under test out of the test output.
// The level stays at debug, so that every log statement still runs.
func TestMain(m *testing.M) {
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	log.Logger = zerolog.New(io.Discard)
	os.Exit(m.Run())
}
