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
	os.Exit(m.Run())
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
