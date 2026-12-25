package harness

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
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
	finishSuite()
	os.Exit(code)
}

// suiteCleanups remove what lives as long as the test process, the last one first. CalmLab fills it under its lock.
var suiteCleanups []func()

// finishSuite runs the clean-up of the suite.
func finishSuite() {
	for _, cleanup := range slices.Backward(suiteCleanups) {
		cleanup()
	}
}

// suiteTB lets helpers that expect a test create things that outlive it. While they are created, a failure ends the test
// that asked for them, in the usual way, so that all running tests can still clean up. Afterwards only Logf and Failed
// are used, which do not need the test any more.
type suiteTB struct {
	// TB is the test that needs the shared thing first.
	testing.TB
}

// Failed is always false: a failed test says nothing about the things that all tests share.
func (suiteTB) Failed() bool { return false }

// Logf prints a message, because the test may be over.
func (suiteTB) Logf(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) }

// Cleanup registers a function for the end of the suite.
func (suiteTB) Cleanup(cleanup func()) { suiteCleanups = append(suiteCleanups, cleanup) }

// SharedStackIsUp checks that NATS, the HTTP endpoints and the storage of the shared stack answer, and that the server in
// it is the one under test.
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
	return stackRunsServerImage(stack.HTTPURL)
}

// stackRunsServerImage compares the image of the container behind an address with NIMBUS_IMAGE. Otherwise one half of the
// tests could judge another server than the other half. Without containers, or for a stack on another machine, there is
// nothing to compare.
func stackRunsServerImage(address string) error {
	server, err := url.Parse(address)
	if err != nil {
		return err
	}
	if engine() == "none" || !slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, server.Hostname()) {
		return nil
	}
	list, err := runEngine("ps", "--format", "{{.ID}} {{.Ports}}")
	if err != nil {
		return err
	}
	for line := range strings.Lines(list) {
		id, ports, _ := strings.Cut(line, " ")
		if !strings.Contains(ports, ":"+server.Port()+"->") {
			continue
		}
		running, err := runEngine("inspect", "--format", "{{.Image}}", id)
		if err != nil {
			return err
		}
		wanted, err := runEngine("image", "inspect", "--format", "{{.Id}}", ServerImage())
		if err != nil {
			return fmt.Errorf("the server image %s (NIMBUS_IMAGE) is not available: %w", ServerImage(), err)
		}
		if !sameImage(running, wanted) {
			return fmt.Errorf("the stack at %s runs the image %s, but NIMBUS_IMAGE is %s with the id %s. "+
				"Start the stack with that image, for example with make up", address, running, ServerImage(), wanted)
		}
		return nil
	}
	return fmt.Errorf("no container of %s publishes %s, so nobody knows which server answers there. "+
		"Set E2E_CONTAINER_CLI to the engine that runs the stack, or to none", engine(), address)
}

// sameImage compares two image ids. Some versions of the engines print the name of the hash in front, others don't.
func sameImage(first, second string) bool {
	return strings.TrimPrefix(first, "sha256:") == strings.TrimPrefix(second, "sha256:")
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
