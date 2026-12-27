// Package harness holds everything the end-to-end suites share: where the system under test lives, how to talk to it
// over NATS, HTTP and S3, and how to run private copies of it in containers when a test needs to break something.
//
// The harness only knows the contract of NimbusDb. It imports nothing from the main module and reads no server logs for
// assertions, so the same suites can judge any implementation that is packaged as a container image.
package harness

import (
	"os"
	"strconv"
	"testing"
	"time"
)

// Endpoints says where one running NimbusDb and the systems around it can be reached from the test process.
type Endpoints struct {
	// NATSURL is the NATS server that NimbusDb listens on.
	NATSURL string
	// NATSCreds is the content of a creds file for servers that use JWT authentication, or empty.
	NATSCreds string
	// SubjectPrefix is the first part of every NimbusDb subject.
	SubjectPrefix string
	// HTTPURL is the base URL of the health, readiness and metrics endpoints.
	HTTPURL string
	// S3Endpoint is the host:port of the object storage behind NimbusDb.
	S3Endpoint string
	// Bucket is the bucket of that NimbusDb.
	Bucket string
	// S3AccessKey is an access key that may create and remove buckets.
	S3AccessKey string
	// S3SecretKey belongs to S3AccessKey.
	S3SecretKey string
}

// SharedStack returns the endpoints of the stack that is already running, usually the one from compose.yaml.
//
// return:
//   - Endpoints: The values of the E2E_* environment variables, or the defaults that match compose.yaml.
func SharedStack() Endpoints {
	return Endpoints{
		NATSURL:       Setting("E2E_NATS_URL", "nats://nimbusdb-client:throwaway-client-password@localhost:14222"),
		NATSCreds:     Setting("E2E_NATS_CREDS", ""),
		SubjectPrefix: Setting("E2E_SUBJECT_PREFIX", "nimbus"),
		HTTPURL:       Setting("E2E_HTTP_URL", "http://localhost:18080"),
		S3Endpoint:    Setting("E2E_S3_ENDPOINT", "localhost:19000"),
		Bucket:        Setting("E2E_BUCKET", "nimbus-data"),
		S3AccessKey:   Setting("E2E_S3_ACCESS_KEY", "storage-admin"),
		S3SecretKey:   Setting("E2E_S3_SECRET_KEY", "throwaway-admin-secret"),
	}
}

// Setting reads a text setting from the environment.
//
// params:
//   - name: The environment variable.
//   - fallback: The value to use when the variable is unset or empty.
//
// return:
//   - string: The configured value or the fallback.
func Setting(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// Number reads a numeric setting from the environment and fails the test when it is not a number.
//
// params:
//   - t: The running test.
//   - name: The environment variable.
//   - fallback: The value to use when the variable is unset or empty.
//
// return:
//   - float64: The configured value or the fallback.
func Number(t testing.TB, name string, fallback float64) float64 {
	t.Helper()
	text := os.Getenv(name)
	if text == "" {
		return fallback
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		t.Fatalf("%s=%q is not a number", name, text)
	}
	return value
}

// Duration reads a duration such as "90s" from the environment and fails the test when it does not parse.
//
// params:
//   - t: The running test.
//   - name: The environment variable.
//   - fallback: The value to use when the variable is unset or empty.
//
// return:
//   - time.Duration: The configured value or the fallback.
func Duration(t testing.TB, name string, fallback time.Duration) time.Duration {
	t.Helper()
	text := os.Getenv(name)
	if text == "" {
		return fallback
	}
	value, err := time.ParseDuration(text)
	if err != nil {
		t.Fatalf("%s=%q is not a duration: %v", name, text, err)
	}
	return value
}
