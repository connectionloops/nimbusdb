package blob

import (
	"NimbusDb/configurations"
	"NimbusDb/internal/s3fake"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
			client, err := NewClient(cfg)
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

// The answer to the check decides whether the server starts, so every answer has to end
// up as the right one of three: usable, unknown, and not usable.
func TestCheckBucket(t *testing.T) {
	answer := func(status int, code string) func(fake *s3fake.Server) {
		return func(fake *s3fake.Server) { answerObjectRequests(fake, status, code) }
	}
	tests := []struct {
		name   string
		change func(fake *s3fake.Server)
		want   error
	}{
		{"usable", func(*s3fake.Server) {}, nil},
		{"somebody has put an object there", func(fake *s3fake.Server) { fake.Put("bucket", probeObject, []byte("x")) }, nil},
		{"no bucket", func(fake *s3fake.Server) { fake.DeleteBucket("bucket") }, ErrBucketNotFound},
		{"no bucket, known only when asked for the object", answer(http.StatusNotFound, "NoSuchBucket"), ErrBucketNotFound},
		{"access denied", answer(http.StatusForbidden, "AccessDenied"), ErrAccessDenied},
		{"unknown access key", answer(http.StatusForbidden, "InvalidAccessKeyId"), ErrCredentialsRefused},
		{"wrong secret key", answer(http.StatusForbidden, "SignatureDoesNotMatch"), ErrCredentialsRefused},
		{"server error", answer(http.StatusInternalServerError, "InternalError"), ErrUnavailable},
		{"unreachable", func(fake *s3fake.Server) { fake.Close() }, ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, fake := newTestClient(t)
			tt.change(fake)
			if err := client.CheckBucket(context.Background()); !errors.Is(err, tt.want) {
				t.Errorf("CheckBucket error = %v, want %v", err, tt.want)
			}
		})
	}
}

// The check needs s3:GetObject and nothing else: it neither lists nor writes, and it does
// not ask for the bucket. The lookup of the region is the MinIO library's own; it goes on
// when that is denied, as a key with the least permissions is.
func TestCheckBucket_NeedsOnlyToReadObjects(t *testing.T) {
	client, fake := newTestClient(t)
	var gets atomic.Int32
	fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/bucket/"+probeObject {
			gets.Add(1)
			return false
		}
		s3fake.WriteError(w, http.StatusForbidden, "AccessDenied")
		return true
	})
	if err := client.CheckBucket(context.Background()); err != nil {
		t.Errorf("CheckBucket failed for a key that may only read objects: %v", err)
	}
	if gets.Load() != 1 {
		t.Errorf("the object was asked for %d times, want once", gets.Load())
	}
}

// An object store that takes the connection and never answers must not hold up the
// start for longer than the caller allows.
func TestCheckBucket_GivesUpWithItsContext(t *testing.T) {
	client, fake := newTestClient(t)
	fake.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done()
		return true
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := client.CheckBucket(ctx); !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CheckBucket error = %v, want ErrUnavailable for a passed deadline", err)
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
