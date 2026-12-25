package blob

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
)

// Create marks the file with the attempt id, and Head returns it.
func TestCreateAndHead(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()

	if _, err := client.Head(ctx, "bucket", "file"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Head of a missing file: error = %v, want ErrNotFound", err)
	}
	if _, err := client.Head(ctx, "no-such-bucket", "file"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Head in a missing bucket: error = %v, want ErrNotFound", err)
	}

	if err := client.Create(ctx, "bucket", "file", []byte("mine"), "attempt-1"); err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := client.Create(ctx, "bucket", "file", []byte("other"), "attempt-2"); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("second Create: error = %v, want ErrAlreadyExists", err)
	}
	if attempt, err := client.Head(ctx, "bucket", "file"); err != nil || attempt != "attempt-1" {
		t.Errorf("Head = %q, %v, want the attempt id of the first Create", attempt, err)
	}
	if bucket, _ := fake.Bucket("bucket"); string(bucket.Objects["file"]) != "mine" {
		t.Errorf("file = %q, want the data of the first Create", bucket.Objects["file"])
	}

	// A file that was written in another way has no attempt id
	if err := client.WriteIfAbsent(ctx, "bucket", "plain", []byte("x")); err != nil {
		t.Fatalf("WriteIfAbsent failed: %v", err)
	}
	if attempt, err := client.Head(ctx, "bucket", "plain"); err != nil || attempt != "" {
		t.Errorf("Head of a file without attempt id = %q, %v", attempt, err)
	}
	if bucket, _ := fake.Bucket("bucket"); len(bucket.Metadata["plain"]) != 0 {
		t.Errorf("WriteIfAbsent stored the metadata %v, want none", bucket.Metadata["plain"])
	}
}

// The request is sent twice on the way: the file is ours although the answer says it exists.
func TestCreate_RepeatedRequestCanBeToldFromAForeignFile(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()
	fake.RepeatPuts(func(*http.Request) bool { return true })

	if err := client.Create(ctx, "bucket", "file", []byte("mine"), "attempt-1"); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("repeated Create: error = %v, want ErrAlreadyExists", err)
	}
	if attempt, _ := client.Head(ctx, "bucket", "file"); attempt != "attempt-1" {
		t.Errorf("Head = %q, want our attempt id", attempt)
	}
}

// Like every conditional write, Create and Replace are sent exactly once; Head is
// only a question and is asked again after a server error.
func TestLineOperations_Retries(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()
	var requests atomic.Int32
	fail := func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}

	interceptObject(fake, http.MethodPut, fail)
	if err := client.Create(ctx, "bucket", "file", []byte("x"), "attempt"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Create error = %v, want ErrUnavailable", err)
	}
	if _, err := client.Replace(ctx, "bucket", "file", []byte("x"), "etag"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Replace error = %v, want ErrUnavailable", err)
	}
	if got := requests.Swap(0); got != 2 {
		t.Errorf("Create and Replace sent %d requests, want one each", got)
	}
	interceptObject(fake, http.MethodHead, fail)
	if _, err := client.Head(ctx, "bucket", "file"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Head error = %v, want ErrUnavailable", err)
	}
	if got := requests.Load(); got != maxRetries {
		t.Errorf("Head sent %d requests, want %d", got, maxRetries)
	}
}

// A lost answer of Create is not "already exists": nothing sends the request again.
func TestCreate_LostAnswerIsUnavailable(t *testing.T) {
	client, fake := newTestClient(t)
	fake.LoseAnswers(func(r *http.Request) bool { return r.Method == http.MethodPut })

	err := client.Create(context.Background(), "bucket", "file", []byte("stored"), "attempt")
	if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrAlreadyExists) {
		t.Errorf("Create error = %v, want ErrUnavailable", err)
	}
	if bucket, _ := fake.Bucket("bucket"); string(bucket.Objects["file"]) != "stored" {
		t.Error("the file was not stored")
	}
}

func TestHead_Denied(t *testing.T) {
	client, fake := newTestClient(t)
	interceptObject(fake, http.MethodHead, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	if _, err := client.Head(context.Background(), "bucket", "file"); !errors.Is(err, ErrAccessDenied) {
		t.Errorf("Head error = %v, want ErrAccessDenied", err)
	}
}

// Replace writes only over the state the caller knows.
func TestReadWithETagAndReplace(t *testing.T) {
	client, fake := newTestClient(t)
	ctx := context.Background()

	// Empty etag: the file must not exist
	first, err := client.Replace(ctx, "bucket", "file", []byte("one"), "")
	if err != nil || first == "" {
		t.Fatalf("Replace of a missing file = %q, %v", first, err)
	}
	if _, err := client.Replace(ctx, "bucket", "file", []byte("again"), ""); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("Replace with an empty etag over a file: error = %v, want ErrAlreadyExists", err)
	}

	data, etag, err := client.ReadWithETag(ctx, "bucket", "file", 100)
	if err != nil || string(data) != "one" || etag != first {
		t.Fatalf("ReadWithETag = %q, %q, %v, want the data and the etag %q", data, etag, err, first)
	}

	second, err := client.Replace(ctx, "bucket", "file", []byte("two"), etag)
	if err != nil || second == "" || second == first {
		t.Fatalf("Replace with the current etag = %q, %v, want a new etag", second, err)
	}
	// The etag from before is no longer the one of the file
	if _, err := client.Replace(ctx, "bucket", "file", []byte("three"), first); !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("Replace with an old etag: error = %v, want ErrAlreadyExists", err)
	}
	if _, err := client.Replace(ctx, "bucket", "file", []byte("three"), second); err != nil {
		t.Errorf("Replace with the etag of the last Replace failed: %v", err)
	}

	fake.Delete("bucket", "file")
	if _, err := client.Replace(ctx, "bucket", "file", []byte("four"), second); !errors.Is(err, ErrNotFound) {
		t.Errorf("Replace of a deleted file: error = %v, want ErrNotFound", err)
	}
	if _, _, err := client.ReadWithETag(ctx, "bucket", "file", 100); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReadWithETag of a deleted file: error = %v, want ErrNotFound", err)
	}
}
