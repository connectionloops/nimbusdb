package configurations

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// testCreds has the shape of a creds file. The content is not a real credential.
const testCreds = "-----BEGIN NATS USER JWT-----\ncreds-jwt\n------END NATS USER JWT------\n"

// envNames lists every environment variable NimbusDb reads.
var envNames = []string{
	"SHARD_COUNT", "HEALTH_PORT", "LOG_LEVEL", "SHUTDOWN_TIMEOUT",
	"BLOB_ENDPOINT", "BLOB_ACCESS_KEY_ID", "BLOB_SECRET_ACCESS_KEY", "BLOB_BUCKET", "BLOB_USE_SSL",
	"NATS_URL", "NATS_CREDS", "NATS_SUBJECT_PREFIX",
	"DB_WORKER_COUNT", "DB_WORKER_QUEUE_SIZE", "DB_REQUEST_TIMEOUT",
	"DB_LINE_READERS", "DB_MAX_CONCURRENT_READS", "DB_POINT_CACHE_MB", "DB_MANIFEST_CACHE_MB",
	"DB_POINT_CACHE_DELAY",
}

// isolate empties every variable NimbusDb reads and moves to an empty directory, so that
// neither the shell of the developer nor a stray .config.yml can influence a test.
func isolate(t *testing.T) {
	t.Helper()
	for _, name := range envNames {
		t.Setenv(name, "")
	}
	t.Chdir(t.TempDir())
}

// setRequiredEnv sets the values that have no default.
func setRequiredEnv(t *testing.T) {
	t.Helper()
	t.Setenv("BLOB_ENDPOINT", "store:9000")
	t.Setenv("BLOB_ACCESS_KEY_ID", "key-id")
	t.Setenv("BLOB_SECRET_ACCESS_KEY", "blob-secret")
	t.Setenv("BLOB_BUCKET", "my-bucket")
}

// writeFile writes content to a new YAML file and returns its path.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// captureLog sends the global logger to a buffer until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	previous := log.Logger
	t.Cleanup(func() { log.Logger = previous })
	buffer := &bytes.Buffer{}
	log.Logger = zerolog.New(buffer)
	return buffer
}

// requireError fails the test unless err contains every one of the given texts.
func requireError(t *testing.T, err error, texts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error containing %q, got none", texts)
	}
	for _, text := range texts {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("error %q does not contain %q", err, text)
		}
	}
}
