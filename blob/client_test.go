package blob

import (
	"NimbusDb/configurations"
	"NimbusDb/internal/s3fake"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// failListBuckets makes the fake answer ListBuckets with the given S3 error.
func failListBuckets(fake *s3fake.Server, status int, code string) {
	fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/" {
			return false
		}
		s3fake.WriteError(w, status, code)
		return true
	})
}

// Whether endpoint and credentials are set is checked in package configurations. What
// the MinIO library refuses on top of that must still fail the start.
func TestNewClient_FailsOnAnEndpointTheLibraryRefuses(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()

	tests := []struct {
		name    string
		change  func(cfg *configurations.Config)
		wantErr string
	}{
		{"no endpoint", func(cfg *configurations.Config) { cfg.Blob.Endpoint = "" }, "failed to create MinIO client"},
		{"endpoint with path", func(cfg *configurations.Config) { cfg.Blob.Endpoint = "localhost:1/path" }, "failed to create MinIO client"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(fake)
			tt.change(cfg)
			client, err := NewClient(context.Background(), cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewClient error = %v, want it to contain %q", err, tt.wantErr)
			}
			if client != nil {
				t.Fatal("NewClient returned a client together with an error")
			}
		})
	}
}

func TestNewClient_Succeeds(t *testing.T) {
	client, _ := newTestClient(t)
	if client == nil {
		t.Fatal("NewClient returned nil without an error")
	}
}

// A least-privilege key may not list buckets. The answer still proves that the store is
// reachable and knows the key, so startup must not fail.
func TestNewClient_AcceptsAccessDeniedOnListBuckets(t *testing.T) {
	fake := s3fake.New()
	defer fake.Close()
	failListBuckets(fake, http.StatusForbidden, "AccessDenied")

	if _, err := NewClient(context.Background(), testConfig(fake)); err != nil {
		t.Fatalf("NewClient failed for a key that may not list buckets: %v", err)
	}
}

func TestNewClient_FailsOnBadCredentials(t *testing.T) {
	for _, code := range []string{"InvalidAccessKeyId", "SignatureDoesNotMatch"} {
		t.Run(code, func(t *testing.T) {
			fake := s3fake.New()
			defer fake.Close()
			failListBuckets(fake, http.StatusForbidden, code)

			_, err := NewClient(context.Background(), testConfig(fake))
			if err == nil || !strings.Contains(err.Error(), "failed to connect to MinIO") {
				t.Fatalf("NewClient error = %v, want a connection failure", err)
			}
		})
	}
}

func TestNewClient_FailsWhenUnreachable(t *testing.T) {
	fake := s3fake.New()
	cfg := testConfig(fake)
	fake.Close() // nothing listens on the port any more

	_, err := NewClient(context.Background(), cfg)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("NewClient error = %v, want ErrUnavailable", err)
	}
}

// An object store that takes the connection and never answers must not hold up the
// start for longer than the limit of the check.
func TestCheckConnection_GivesUpAtItsLimit(t *testing.T) {
	client, fake := newTestClient(t)
	fake.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done()
		return true
	})

	// The test itself gives up after 10 seconds, so that it cannot hang
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	started := time.Now()
	err := client.checkConnection(ctx, 50*time.Millisecond)

	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("checkConnection error = %v, want ErrUnavailable for a passed deadline", err)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("checkConnection took %v with a limit of 50ms", took)
	}
}

// The limit of the check at startup is part of the behaviour: long enough for a slow
// object store, and short enough to fail a start that an orchestrator is waiting for.
func TestStartupCheckTimeoutIsTenSeconds(t *testing.T) {
	if startupCheckTimeout != 10*time.Second {
		t.Errorf("startupCheckTimeout = %v, want 10s", startupCheckTimeout)
	}
}

func TestNewTransport_HasOneIdleConnectionPerWorker(t *testing.T) {
	cfg := &configurations.Config{}
	// 77 = 45 workers + 4 line readers with 8 fetches each
	cfg.Db.WorkerCount, cfg.Db.LineReaders, cfg.Db.MaxConcurrentReads = 45, 4, 8

	transport, err := newTransport(cfg)
	if err != nil {
		t.Fatalf("newTransport failed: %v", err)
	}
	if transport.MaxIdleConnsPerHost != 77 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 77: one for each worker and for each fetch of a line reader", transport.MaxIdleConnsPerHost)
	}
	if transport.MaxIdleConns != 256 {
		t.Errorf("MaxIdleConns = %d, want the 256 of the MinIO library, which is enough for 77", transport.MaxIdleConns)
	}
	if transport.TLSClientConfig != nil {
		t.Error("TLS is configured although useSSL is false")
	}

	// The limit for all hosts caps the one per host, so it must not be lower
	cfg.Db.WorkerCount = 968
	transport, err = newTransport(cfg)
	if err != nil {
		t.Fatalf("newTransport with 1000 workers failed: %v", err)
	}
	if transport.MaxIdleConnsPerHost != 1000 || transport.MaxIdleConns != 1000 {
		t.Errorf("idle connections per host and in total = %d and %d, want 1000 for 968 workers and 32 fetches",
			transport.MaxIdleConnsPerHost, transport.MaxIdleConns)
	}

	cfg.Blob.UseSSL = true
	transport, err = newTransport(cfg)
	if err != nil {
		t.Fatalf("newTransport with SSL failed: %v", err)
	}
	if transport.TLSClientConfig == nil {
		t.Error("TLS is not configured although useSSL is true")
	}
}
