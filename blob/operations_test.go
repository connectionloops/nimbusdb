package blob

import (
	"NimbusDb/internal/s3fake"
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// object returns the stored content of an object in the test bucket.
func object(t *testing.T, fake *s3fake.Server, key string) []byte {
	t.Helper()
	bucket, _ := fake.Bucket("bucket")
	data, ok := bucket.Objects[key]
	if !ok {
		t.Fatalf("object %q does not exist", key)
	}
	return data
}

// interceptObject installs an interceptor that only sees requests for objects of the
// test bucket with the given method. Bucket lookups of the MinIO client pass through.
func interceptObject(fake *s3fake.Server, method string, handle func(w http.ResponseWriter, r *http.Request)) {
	fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != method || !strings.HasPrefix(r.URL.Path, "/bucket/") || len(r.URL.Path) == len("/bucket/") {
			return false
		}
		handle(w, r)
		return true
	})
}

func TestWriteAndRead_RoundTrip(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()

	tests := []struct {
		name string
		data []byte
	}{
		{"text", []byte("hello world")},
		{"binary", []byte{0, 1, 2, 255, 254, 0}},
		{"empty", []byte{}},
		{"nil", nil},
		{"larger than one chunk", bytes.Repeat([]byte("0123456789abcdef"), 20000)}, // 320 KB
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := "dir/" + strings.ReplaceAll(tt.name, " ", "-")
			if err := client.Write(ctx, "bucket", key, tt.data); err != nil {
				t.Fatalf("Write failed: %v", err)
			}
			if stored := object(t, fake, key); !bytes.Equal(stored, tt.data) {
				t.Fatalf("stored %d bytes, want the %d bytes written", len(stored), len(tt.data))
			}

			got, err := client.Read(ctx, "bucket", key, int64(len(tt.data)))
			if err != nil {
				t.Fatalf("Read failed: %v", err)
			}
			if !bytes.Equal(got, tt.data) {
				t.Fatalf("read %d bytes, want the %d bytes written", len(got), len(tt.data))
			}
		})
	}
}

func TestWrite_ReplacesExistingObject(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()

	for _, content := range []string{"first", "second"} {
		if err := client.Write(ctx, "bucket", "key", []byte(content)); err != nil {
			t.Fatalf("Write(%q) failed: %v", content, err)
		}
	}
	if got := string(object(t, fake, "key")); got != "second" {
		t.Errorf("object = %q, want %q", got, "second")
	}
}

// One PUT per write: a multipart upload would not be atomic for create-only writes
// and would cost several round trips. The MinIO library switches to multipart above
// 16 MiB unless told otherwise, so the object must be larger than that.
func TestWrite_UsesOneRequest(t *testing.T) {
	client, fake := newTestClient(t)
	var puts, multipart atomic.Int32
	var contentType atomic.Value
	fake.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		query := r.URL.Query()
		if r.Method == http.MethodPost || query.Has("uploads") || query.Has("uploadId") || query.Has("partNumber") {
			multipart.Add(1)
		}
		if r.Method == http.MethodPut {
			puts.Add(1)
			contentType.Store(r.Header.Get("Content-Type"))
		}
		return false
	})
	data := bytes.Repeat([]byte("0123456789abcdef"), 17<<16) // 17 MiB

	if err := client.Write(context.Background(), "bucket", "key", data); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if puts.Load() != 1 || multipart.Load() != 0 {
		t.Errorf("Write sent %d PUT requests and %d requests of a multipart upload, want 1 and 0", puts.Load(), multipart.Load())
	}
	if stored := object(t, fake, "key"); !bytes.Equal(stored, data) {
		t.Errorf("the stored object has %d bytes and differs from the %d bytes written", len(stored), len(data))
	}
	if contentType.Load() != "application/octet-stream" {
		t.Errorf("Content-Type = %v, want application/octet-stream", contentType.Load())
	}
}

func TestWriteIfAbsent_CreatesOnlyOnce(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()

	if err := client.WriteIfAbsent(ctx, "bucket", "key", []byte("first")); err != nil {
		t.Fatalf("first WriteIfAbsent failed: %v", err)
	}
	err := client.WriteIfAbsent(ctx, "bucket", "key", []byte("second"))
	if !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second WriteIfAbsent error = %v, want ErrAlreadyExists", err)
	}
	if got := string(object(t, fake, "key")); got != "first" {
		t.Errorf("object = %q, want the first content to be kept", got)
	}
}

// The existence check must be done by the object store. A check in the client
// (stat, then put) lets several concurrent writers win.
func TestWriteIfAbsent_HasOneWinnerUnderConcurrency(t *testing.T) {
	client, _ := newTestClient(t)
	const writers = 16

	var wins, conflicts atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := client.WriteIfAbsent(context.Background(), "bucket", "raced", []byte{byte(i)})
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrAlreadyExists):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()

	if wins.Load() != 1 || conflicts.Load() != writers-1 {
		t.Errorf("got %d winners and %d conflicts, want 1 and %d", wins.Load(), conflicts.Load(), writers-1)
	}
}

func TestWrite_DoesNotSendCondition(t *testing.T) {
	client, fake := newTestClient(t)
	var condition atomic.Value
	interceptObject(fake, http.MethodPut, func(w http.ResponseWriter, r *http.Request) {
		condition.Store(r.Header.Get("If-None-Match"))
		w.WriteHeader(http.StatusOK)
	})

	if err := client.Write(context.Background(), "bucket", "key", []byte("x")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if condition.Load() != "" {
		t.Errorf("Write sent If-None-Match %q, want none", condition.Load())
	}
	if err := client.WriteIfAbsent(context.Background(), "bucket", "key", []byte("x")); err != nil {
		t.Fatalf("WriteIfAbsent failed: %v", err)
	}
	if condition.Load() != "*" {
		t.Errorf("WriteIfAbsent sent If-None-Match %q, want *", condition.Load())
	}
}

func TestReadAndWrite_MissingObjectOrBucket(t *testing.T) {
	client, _ := newTestClient(t)
	ctx := context.Background()

	if _, err := client.Read(ctx, "bucket", "missing", 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read of a missing object: error = %v, want ErrNotFound", err)
	}
	if _, err := client.Read(ctx, "no-such-bucket", "key", 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read from a missing bucket: error = %v, want ErrNotFound", err)
	}
	if err := client.Write(ctx, "no-such-bucket", "key", []byte("x")); !errors.Is(err, ErrNotFound) {
		t.Errorf("Write to a missing bucket: error = %v, want ErrNotFound", err)
	}
	if err := client.WriteIfAbsent(ctx, "no-such-bucket", "key", []byte("x")); !errors.Is(err, ErrNotFound) {
		t.Errorf("WriteIfAbsent to a missing bucket: error = %v, want ErrNotFound", err)
	}
}

func TestRead_SizeLimit(t *testing.T) {
	client, _ := newTestClient(t)
	ctx := context.Background()
	data := bytes.Repeat([]byte("x"), 1000)
	if err := client.Write(ctx, "bucket", "key", data); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	got, err := client.Read(ctx, "bucket", "key", 1000)
	if err != nil || len(got) != 1000 {
		t.Errorf("Read at the limit: %d bytes, error %v; want 1000 bytes", len(got), err)
	}
	got, err = client.Read(ctx, "bucket", "key", 999)
	if !errors.Is(err, ErrTooLarge) || got != nil {
		t.Errorf("Read one byte above the limit: %d bytes, error %v; want ErrTooLarge", len(got), err)
	}
}

// An oversize object is refused from the response headers. The body, possibly
// gigabytes, must not be downloaded first.
func TestRead_RefusesOversizeObjectWithoutReadingIt(t *testing.T) {
	client, fake := newTestClient(t)
	release := make(chan struct{})
	defer close(release)
	interceptObject(fake, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1000000000")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release // the body never comes
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := client.Read(ctx, "bucket", "huge", 1<<20)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Read error = %v, want ErrTooLarge", err)
	}
}

func TestRead_FailsWithoutContentLength(t *testing.T) {
	client, fake := newTestClient(t)
	interceptObject(fake, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush() // flushing before the end makes the response chunked
		_, _ = w.Write([]byte("data"))
	})

	_, err := client.Read(context.Background(), "bucket", "key", 100)
	if err == nil || !strings.Contains(err.Error(), "did not report its size") {
		t.Fatalf("Read error = %v, want a missing size error", err)
	}
}

func TestRead_CutOffBodyIsUnavailable(t *testing.T) {
	client, fake := newTestClient(t)
	interceptObject(fake, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		_, _ = w.Write([]byte("only this")) // the server closes the connection after a short body
	})

	_, err := client.Read(context.Background(), "bucket", "key", 100)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Read error = %v, want ErrUnavailable", err)
	}
}

// A failing object store is retried, but only a few times: the library default of 10
// tries with backoff would outlast every request timeout.
func TestRead_RetriesServerErrorsThreeTimes(t *testing.T) {
	client, fake := newTestClient(t)
	var attempts atomic.Int32
	interceptObject(fake, http.MethodGet, func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		s3fake.WriteError(w, http.StatusServiceUnavailable, "SlowDown")
	})

	_, err := client.Read(context.Background(), "bucket", "key", 100)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Read error = %v, want ErrUnavailable", err)
	}
	if attempts.Load() != 3 {
		t.Errorf("object store was asked %d times, want 3", attempts.Load())
	}
}

func TestReadAndWrite_OtherStorageErrorsAreNotTyped(t *testing.T) {
	client, fake := newTestClient(t)
	fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("location") {
			return false
		}
		s3fake.WriteError(w, http.StatusForbidden, "SignatureDoesNotMatch")
		return true
	})
	ctx := context.Background()

	_, readErr := client.Read(ctx, "bucket", "key", 100)
	writeErr := client.Write(ctx, "bucket", "key", []byte("x"))
	for _, err := range []error{readErr, writeErr} {
		if err == nil {
			t.Fatal("expected an error for SignatureDoesNotMatch")
		}
		for _, typed := range []error{ErrNotFound, ErrAlreadyExists, ErrTooLarge, ErrAccessDenied, ErrInvalidName, ErrUnavailable} {
			if errors.Is(err, typed) {
				t.Errorf("error %v matches %v, want no typed error", err, typed)
			}
		}
	}
}

func TestReadAndWrite_DeadlineIsUnavailable(t *testing.T) {
	client, fake := newTestClient(t)
	// Warm up the bucket lookup of the MinIO client, so that only object requests hang.
	if err := client.Write(context.Background(), "bucket", "key", []byte("x")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	fake.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done() // hang until the client gives up
		return true
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := client.Read(ctx, "bucket", "key", 100); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Read error = %v, want ErrUnavailable", err)
	}
	if err := client.Write(ctx, "bucket", "key", []byte("y")); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Write error = %v, want ErrUnavailable", err)
	}
}

func TestCreateBucket_RejectsInvalidNames(t *testing.T) {
	client, fake := newTestClient(t)
	for _, name := range []string{"", "ab", "Upper-Case", "has_underscore", "double..dot", "-starts-with-dash", strings.Repeat("a", 64)} {
		err := client.CreateBucket(context.Background(), name)
		if err == nil || !strings.Contains(err.Error(), "invalid bucket name") {
			t.Errorf("CreateBucket(%q) error = %v, want an invalid name error", name, err)
		}
		if _, exists := fake.Bucket(name); exists {
			t.Errorf("CreateBucket(%q) created the bucket", name)
		}
	}
}

// assertConfigured checks that a bucket has versioning and both lifecycle rules,
// with the day counts of testConfig.
func assertConfigured(t *testing.T, fake *s3fake.Server, name string) {
	t.Helper()
	bucket, exists := fake.Bucket(name)
	if !exists {
		t.Fatalf("bucket %q does not exist", name)
	}
	if !strings.Contains(bucket.Versioning, "<Status>Enabled</Status>") {
		t.Errorf("versioning = %q, want it enabled", bucket.Versioning)
	}
	wantRules := []string{
		"<Rule><DelMarkerExpiration><Days>3</Days></DelMarkerExpiration><ID>CleanDeleteMarkers</ID><Status>Enabled</Status>",
		"<ID>CleanOldVersions</ID><NoncurrentVersionExpiration><NoncurrentDays>7</NoncurrentDays></NoncurrentVersionExpiration><Status>Enabled</Status>",
	}
	for _, rule := range wantRules {
		if !strings.Contains(bucket.Lifecycle, rule) {
			t.Errorf("lifecycle = %q, want it to contain %q", bucket.Lifecycle, rule)
		}
	}
}

func TestCreateBucket_CreatesVersionedBucketWithLifecycle(t *testing.T) {
	client, fake := newTestClient(t)
	if err := client.CreateBucket(context.Background(), "new-bucket"); err != nil {
		t.Fatalf("CreateBucket failed: %v", err)
	}
	assertConfigured(t, fake, "new-bucket")
}

func TestCreateBucket_ConfiguresExistingBucketAndKeepsItsObjects(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()
	if err := client.Write(ctx, "bucket", "key", []byte("kept")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	for i := 0; i < 2; i++ { // the second call checks that it can be repeated
		if err := client.CreateBucket(ctx, "bucket"); err != nil {
			t.Fatalf("CreateBucket call %d failed: %v", i+1, err)
		}
	}
	assertConfigured(t, fake, "bucket")
	if got := string(object(t, fake, "key")); got != "kept" {
		t.Errorf("object = %q after CreateBucket, want it untouched", got)
	}
}

func TestCreateBucket_ReportsTheFailingStep(t *testing.T) {
	tests := []struct {
		name    string
		bucket  string
		fails   func(r *http.Request) bool
		wantErr string
	}{
		{"exists check", "bucket", func(r *http.Request) bool { return r.Method == http.MethodHead }, "failed to check if bucket exists"},
		{"create", "new-bucket", func(r *http.Request) bool { return r.Method == http.MethodPut && r.URL.RawQuery == "" }, "failed to create bucket new-bucket"},
		{"versioning", "bucket", func(r *http.Request) bool { return r.URL.Query().Has("versioning") }, "failed to enable versioning on bucket bucket"},
		{"lifecycle", "bucket", func(r *http.Request) bool { return r.URL.Query().Has("lifecycle") }, "failed to apply lifecycle rules to bucket bucket"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, fake := newTestClient(t)
			fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if !tt.fails(r) {
					return false
				}
				s3fake.WriteError(w, http.StatusForbidden, "AccessDenied")
				return true
			})

			err := client.CreateBucket(context.Background(), tt.bucket)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("CreateBucket error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// answerObjectRequests makes the fake answer every object request with an S3 error.
func answerObjectRequests(fake *s3fake.Server, status int, code string) {
	fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Has("location") {
			return false
		}
		s3fake.WriteError(w, status, code)
		return true
	})
}

// allOperations runs a read, a write and a create-only write and returns their errors.
func allOperations(client *Client) map[string]error {
	ctx := context.Background()
	_, readErr := client.Read(ctx, "bucket", "key", 100)
	return map[string]error{
		"Read":          readErr,
		"Write":         client.Write(ctx, "bucket", "key", []byte("x")),
		"WriteIfAbsent": client.WriteIfAbsent(ctx, "bucket", "key", []byte("x")),
	}
}

func TestAllOperations_TypedStorageAnswers(t *testing.T) {
	tests := []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"key may not use the bucket", http.StatusForbidden, "AccessDenied", ErrAccessDenied},
		{"name the store does not accept", http.StatusBadRequest, "XMinioInvalidObjectName", ErrInvalidName},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, fake := newTestClient(t)
			answerObjectRequests(fake, tt.status, tt.code)
			for operation, err := range allOperations(client) {
				if !errors.Is(err, tt.want) {
					t.Errorf("%s error = %v, want %v", operation, err, tt.want)
				}
			}
		})
	}
}

// S3 says "try again later" in several ways that are not a 5xx status.
func TestAllOperations_BusyStorageIsUnavailable(t *testing.T) {
	tests := []struct {
		name   string
		status int
		code   string
	}{
		{"request timeout", http.StatusBadRequest, "RequestTimeout"},
		{"too many requests", http.StatusTooManyRequests, "TooManyRequests"},
		{"slow down", http.StatusServiceUnavailable, "SlowDown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, fake := newTestClient(t)
			answerObjectRequests(fake, tt.status, tt.code)
			for operation, err := range allOperations(client) {
				if !errors.Is(err, ErrUnavailable) {
					t.Errorf("%s error = %v, want ErrUnavailable", operation, err)
				}
			}
		})
	}
}

// countPuts returns a request selector that counts the object PUT requests and selects them.
func countPuts(puts *atomic.Int32) func(r *http.Request) bool {
	return func(r *http.Request) bool {
		isPut := r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/bucket/k")
		if isPut {
			puts.Add(1)
		}
		return isPut
	}
}

// The create is stored, but its answer never arrives. A retry would find the object
// the first attempt created and report "already exists" to the client that created it.
// So there must be no retry, neither by the MinIO client nor by net/http, and the
// caller learns that the outcome is unknown.
func TestWriteIfAbsent_LostAnswerIsUnavailableNotAlreadyExists(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()
	// A first request, so that the create goes over a connection that is already in use:
	// that is the case in which net/http resends some requests on its own.
	if err := client.Write(ctx, "bucket", "warm-up", []byte("x")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	var puts atomic.Int32
	fake.LoseAnswers(countPuts(&puts))

	err := client.WriteIfAbsent(ctx, "bucket", "key", []byte("created"))

	if errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("the create that stored the object was told that it already exists: %v", err)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("WriteIfAbsent error = %v, want ErrUnavailable", err)
	}
	if puts.Load() != 1 {
		t.Errorf("the create was sent %d times, want once", puts.Load())
	}
	if got := string(object(t, fake, "key")); got != "created" {
		t.Errorf("object = %q, want the content of the create", got)
	}
}

func TestWriteIfAbsent_IsNotRetriedOnServerErrors(t *testing.T) {
	client, fake := newTestClient(t)
	var puts atomic.Int32
	interceptObject(fake, http.MethodPut, func(w http.ResponseWriter, _ *http.Request) {
		puts.Add(1)
		s3fake.WriteError(w, http.StatusServiceUnavailable, "SlowDown")
	})

	err := client.WriteIfAbsent(context.Background(), "bucket", "key", []byte("x"))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("WriteIfAbsent error = %v, want ErrUnavailable", err)
	}
	if puts.Load() != 1 {
		t.Errorf("the create was sent %d times, want once", puts.Load())
	}
}

// Replacing an object twice gives the same result as once, so plain writes keep their retries.
func TestWrite_IsRetriedAfterALostAnswer(t *testing.T) {
	client, fake := newTestClient(t)
	var puts atomic.Int32
	count := countPuts(&puts)
	fake.LoseAnswers(func(r *http.Request) bool { return count(r) && puts.Load() == 1 })

	if err := client.Write(context.Background(), "bucket", "key", []byte("written")); err != nil {
		t.Fatalf("Write failed although only the first answer was lost: %v", err)
	}
	if puts.Load() != 2 {
		t.Errorf("the write was sent %d times, want 2", puts.Load())
	}
}
