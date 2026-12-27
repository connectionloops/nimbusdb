package blob

import (
	"NimbusDb/internal/s3fake"
	"bytes"
	"context"
	"errors"
	"io"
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
			if err := client.Write(ctx, key, tt.data); err != nil {
				t.Fatalf("Write failed: %v", err)
			}
			if stored := object(t, fake, key); !bytes.Equal(stored, tt.data) {
				t.Fatalf("stored %d bytes, want the %d bytes written", len(stored), len(tt.data))
			}

			got, err := client.Read(ctx, key, int64(len(tt.data)))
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
		if err := client.Write(ctx, "key", []byte(content)); err != nil {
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

	if err := client.Write(context.Background(), "key", data); err != nil {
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

	if err := client.WriteIfAbsent(ctx, "key", []byte("first")); err != nil {
		t.Fatalf("first WriteIfAbsent failed: %v", err)
	}
	err := client.WriteIfAbsent(ctx, "key", []byte("second"))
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
			err := client.WriteIfAbsent(context.Background(), "raced", []byte{byte(i)})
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

	if err := client.Write(context.Background(), "key", []byte("x")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if condition.Load() != "" {
		t.Errorf("Write sent If-None-Match %q, want none", condition.Load())
	}
	if err := client.WriteIfAbsent(context.Background(), "key", []byte("x")); err != nil {
		t.Fatalf("WriteIfAbsent failed: %v", err)
	}
	if condition.Load() != "*" {
		t.Errorf("WriteIfAbsent sent If-None-Match %q, want *", condition.Load())
	}
}

func TestRead_MissingObject(t *testing.T) {
	client, _ := newTestClient(t)
	if _, err := client.Read(context.Background(), "missing", 100); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrBucketNotFound) {
		t.Errorf("Read of a missing object: error = %v, want ErrNotFound", err)
	}
}

// A missing bucket is something else than a missing object, and the error for the log
// names it. It disappears here while the client runs: at the first use the MinIO library
// looks up the region of the bucket and would find out in that way.
func TestAllOperations_MissingBucket(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()
	if err := errors.Join(client.Write(ctx, "key", []byte("x")), client.CheckBucket(ctx)); err != nil {
		t.Fatalf("Write or CheckBucket failed: %v", err)
	}
	fake.DeleteBucket("bucket")

	// The answer to a HEAD has no body that could name the bucket. This comes first: after
	// an answer that does, the library looks up the region again and finds out.
	if _, err := client.Head(ctx, "key"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head error = %v, want ErrNotFound", err)
	}

	_, replaceErr := client.Replace(ctx, "key", []byte("x"), "")
	errs := allOperations(client)
	errs["Create"], errs["Replace"] = client.Create(ctx, "key", []byte("x"), "attempt"), replaceErr
	for operation, err := range errs {
		if !errors.Is(err, ErrBucketNotFound) || errors.Is(err, ErrNotFound) {
			t.Errorf("%s error = %v, want ErrBucketNotFound and not ErrNotFound", operation, err)
		} else if !strings.Contains(err.Error(), "key") || !strings.Contains(err.Error(), "bucket bucket") {
			t.Errorf("%s error = %v, want it to name the object and the bucket", operation, err)
		}
	}
}

// A write that needs no file to be there cannot miss one. A 404 for it means that there
// is no bucket, also when the answer does not say so.
func TestWrites_NotFoundMeansTheBucket(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()
	interceptObject(fake, http.MethodPut, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })

	_, created := client.Replace(ctx, "key", []byte("x"), "")
	for operation, err := range map[string]error{
		"Write": client.Write(ctx, "key", []byte("x")), "Create": client.Create(ctx, "key", []byte("x"), "attempt"), "Replace": created,
	} {
		if !errors.Is(err, ErrBucketNotFound) || errors.Is(err, ErrNotFound) {
			t.Errorf("%s error = %v, want ErrBucketNotFound and not ErrNotFound", operation, err)
		}
	}
	if _, err := client.Replace(ctx, "key", []byte("x"), "etag"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Replace with an etag: error = %v, want ErrNotFound", err)
	}
}

func TestRead_SizeLimit(t *testing.T) {
	client, _ := newTestClient(t)
	ctx := context.Background()
	data := bytes.Repeat([]byte("x"), 1000)
	if err := client.Write(ctx, "key", data); err != nil {
		t.Fatalf("Write failed: %v", err)
	}

	got, err := client.Read(ctx, "key", 1000)
	if err != nil || len(got) != 1000 {
		t.Errorf("Read at the limit: %d bytes, error %v; want 1000 bytes", len(got), err)
	}
	got, err = client.Read(ctx, "key", 999)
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
	_, err := client.Read(ctx, "huge", 1<<20)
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

	_, err := client.Read(context.Background(), "key", 100)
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

	_, err := client.Read(context.Background(), "key", 100)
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

	_, err := client.Read(context.Background(), "key", 100)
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
		s3fake.WriteError(w, http.StatusBadRequest, "InvalidArgument")
		return true
	})
	ctx := context.Background()

	_, readErr := client.Read(ctx, "key", 100)
	writeErr := client.Write(ctx, "key", []byte("x"))
	for _, err := range []error{readErr, writeErr} {
		if err == nil {
			t.Fatal("expected an error for InvalidArgument")
		}
		for _, typed := range []error{
			ErrNotFound, ErrBucketNotFound, ErrAlreadyExists, ErrTooLarge, ErrAccessDenied, ErrCredentialsRefused, ErrInvalidName, ErrUnavailable,
		} {
			if errors.Is(err, typed) {
				t.Errorf("error %v matches %v, want no typed error", err, typed)
			}
		}
	}
}

func TestReadAndWrite_DeadlineIsUnavailable(t *testing.T) {
	client, fake := newTestClient(t)
	// Warm up the bucket lookup of the MinIO client, so that only object requests hang.
	if err := client.Write(context.Background(), "key", []byte("x")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	fake.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done() // hang until the client gives up
		return true
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := client.Read(ctx, "key", 100); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Read error = %v, want ErrUnavailable", err)
	}
	if err := client.Write(ctx, "key", []byte("y")); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Write error = %v, want ErrUnavailable", err)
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
	_, readErr := client.Read(ctx, "key", 100)
	return map[string]error{
		"Read":          readErr,
		"Write":         client.Write(ctx, "key", []byte("x")),
		"WriteIfAbsent": client.WriteIfAbsent(ctx, "key", []byte("x")),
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
		{"wrong secret key", http.StatusForbidden, "SignatureDoesNotMatch", ErrCredentialsRefused},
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
	if err := client.Write(ctx, "warm-up", []byte("x")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	var puts atomic.Int32
	fake.LoseAnswers(countPuts(&puts))

	err := client.WriteIfAbsent(ctx, "key", []byte("created"))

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

	err := client.WriteIfAbsent(context.Background(), "key", []byte("x"))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("WriteIfAbsent error = %v, want ErrUnavailable", err)
	}
	if puts.Load() != 1 {
		t.Errorf("the create was sent %d times, want once", puts.Load())
	}
}

// Go's HTTP transport repeats a request by itself when a connection it took from its
// pool turns out to be dead, but only a request it takes for repeatable: a GET or a
// HEAD, or one with an Idempotency-Key header. A PUT of ours must never be one of
// them, or a write would be sent twice without anybody knowing. So every kind of
// write is sent here on a connection that was used before, the object store carries
// it out and hangs up without an answer, which is exactly when the transport would
// try again, and the object store must have seen it once.
func TestWrites_AreNotRepeatedByTheTransport(t *testing.T) {
	writes := map[string]func(client *Client) error{
		"Write":         func(c *Client) error { return c.Write(context.Background(), "key", []byte("x")) },
		"WriteIfAbsent": func(c *Client) error { return c.WriteIfAbsent(context.Background(), "key", []byte("x")) },
		"Create":        func(c *Client) error { return c.Create(context.Background(), "key", []byte("x"), "attempt") },
		"Replace": func(c *Client) error {
			_, err := c.Replace(context.Background(), "key", []byte("x"), "")
			return err
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			client, fake := newTestClient(t)
			// The connection is in the pool after this, and the bucket lookup is done
			if err := client.Write(context.Background(), "warm-up", []byte("x")); err != nil {
				t.Fatalf("Write failed: %v", err)
			}

			var puts atomic.Int32
			var idempotent atomic.Bool
			count := countPuts(&puts)
			fake.LoseAnswers(func(r *http.Request) bool {
				if r.Header.Get("Idempotency-Key") != "" || r.Header.Get("X-Idempotency-Key") != "" {
					idempotent.Store(true)
				}
				return count(r)
			})
			if err := write(client); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("error = %v, want ErrUnavailable for the lost answer", err)
			}
			if puts.Load() != 1 {
				t.Errorf("the object store received the write %d times, want once", puts.Load())
			}
			if idempotent.Load() {
				t.Error("the write carries an idempotency header, which allows the transport to send it again")
			}
		})
	}
}

// The control for the test above: the same situation with a GET, sent through the
// same kind of transport without the MinIO client in between, is sent twice. So the
// object store hanging up on a used connection really is what makes the transport
// try again, and the single PUT above is the transport's decision and not luck.
func TestWrites_ControlTheTransportDoesRepeatAGet(t *testing.T) {
	fake := s3fake.New()
	t.Cleanup(fake.Close)
	fake.CreateBucket("bucket")
	fake.Put("bucket", "key", []byte("x"))
	transport, err := newTransport(testConfig(fake))
	if err != nil {
		t.Fatalf("newTransport failed: %v", err)
	}
	t.Cleanup(transport.CloseIdleConnections)
	raw := &http.Client{Transport: transport}
	url := "http://" + fake.Endpoint() + "/bucket/key"

	// The connection is in the pool after this
	warmUp, err := raw.Get(url)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, warmUp.Body)
	_ = warmUp.Body.Close()

	var gets atomic.Int32
	fake.LoseAnswers(func(*http.Request) bool {
		gets.Add(1)
		return true
	})
	if lost, err := raw.Get(url); err == nil {
		_ = lost.Body.Close()
		t.Fatal("the GET got an answer although every answer is lost")
	}
	// Once on the used connection, once more on a new one; then the transport gives up
	if gets.Load() != 2 {
		t.Errorf("the object store received the GET %d times, want 2: the transport did not try again", gets.Load())
	}
}

// A plain write is not sent again by the client either. If it were, the caller would
// see a success and never learn that an earlier try may still arrive.
func TestWrite_IsNotRetriedAfterALostAnswer(t *testing.T) {
	client, fake := newTestClient(t)
	var puts atomic.Int32
	count := countPuts(&puts)
	fake.LoseAnswers(func(r *http.Request) bool { return count(r) && puts.Load() == 1 })

	if err := client.Write(context.Background(), "key", []byte("written")); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Write error = %v, want ErrUnavailable for the lost answer", err)
	}
	if puts.Load() != 1 {
		t.Errorf("the write was sent %d times, want once", puts.Load())
	}
	if got := string(object(t, fake, "key")); got != "written" {
		t.Errorf("object = %q, want the content of the write whose answer was lost", got)
	}
}
