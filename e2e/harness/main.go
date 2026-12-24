package harness

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

// RunSuite is the TestMain of every suite. It checks that the things the suite needs are there, so a missing stack or
// image gives one clear sentence instead of a page of failed tests.
//
// params:
//   - m: The tests of the package.
//   - needs: The checks to run first, for example SharedStackIsUp.
func RunSuite(m *testing.M, needs ...func() error) {
	for _, need := range needs {
		if err := need(); err != nil {
			fmt.Fprintf(os.Stderr, "cannot run this suite: %v\nSee e2e/README.md.\n", err)
			os.Exit(1)
		}
	}
	code := m.Run()
	suite.finish()
	os.Exit(code)
}

// suite owns what lives as long as the test process.
var suite suiteTB

// suiteTB lets helpers that expect a test create things that outlive it.
type suiteTB struct {
	// TB is nil. It only provides the private method that every testing.TB needs.
	testing.TB
	// cleanups run at the end of the suite, the last one first.
	cleanups []func()
}

// Helper does nothing, because there is no test whose line could be reported.
func (*suiteTB) Helper() {}

// Failed is always false: the suite itself makes no assertions.
func (*suiteTB) Failed() bool { return false }

// Logf prints a message.
func (*suiteTB) Logf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

// Fatalf ends the whole suite, because every test that needs the shared thing would fail.
func (s *suiteTB) Fatalf(format string, args ...any) {
	s.Logf("cannot continue: "+format, args...)
	s.finish()
	os.Exit(1)
}

// Fatal is Fatalf for a single error.
func (s *suiteTB) Fatal(args ...any) { s.Fatalf("%s", fmt.Sprint(args...)) }

// Cleanup registers a function for the end of the suite.
func (s *suiteTB) Cleanup(cleanup func()) { s.cleanups = append(s.cleanups, cleanup) }

// finish runs the cleanups.
func (s *suiteTB) finish() {
	for len(s.cleanups) > 0 {
		last := len(s.cleanups) - 1
		cleanup := s.cleanups[last]
		s.cleanups = s.cleanups[:last]
		cleanup()
	}
}

// SharedStackIsUp checks that NATS, the HTTP endpoints and the storage of the shared stack answer.
//
// return:
//   - error: What does not answer, or nil.
func SharedStackIsUp() error {
	stack := SharedStack()
	conn, err := dial(stack)
	if err != nil {
		return fmt.Errorf("NATS (E2E_NATS_URL) is not reachable, is the stack up? %w", err)
	}
	conn.Close()
	response, err := httpClient.Get(stack.HTTPURL + "/ready")
	if err != nil {
		return fmt.Errorf("NimbusDb (E2E_HTTP_URL) is not reachable, is the stack up? %w", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s/ready answers %d", stack.HTTPURL, response.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := minio.New(stack.S3Endpoint, &minio.Options{Creds: storageLogin(stack)})
	if err == nil {
		_, err = client.ListBuckets(ctx)
	}
	if err != nil {
		return fmt.Errorf("storage (E2E_S3_ENDPOINT) does not answer: %w", err)
	}
	return nil
}

// ServerImageExists checks that the container engine has the server image that the labs will start.
//
// return:
//   - error: Why no lab can be started, or nil.
func ServerImageExists() error {
	if engine() == "none" {
		return nil
	}
	if _, err := runEngine("image", "inspect", "--format", "{{.Id}}", ServerImage()); err != nil {
		return fmt.Errorf("the server image %s (NIMBUS_IMAGE) is not available: %w", ServerImage(), err)
	}
	return nil
}
