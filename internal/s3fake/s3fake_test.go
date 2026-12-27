package s3fake

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

// do sends one request to the fake and returns status and body.
func do(t *testing.T, fake *Server, method, path, body string, headers ...string) (int, string) {
	t.Helper()
	request, err := http.NewRequest(method, "http://"+fake.Endpoint()+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	content, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(content)
}

// expect sends one request and checks the status and that the body contains a text.
func expect(t *testing.T, fake *Server, wantStatus int, wantBody, method, path, body string, headers ...string) {
	t.Helper()
	status, got := do(t, fake, method, path, body, headers...)
	if status != wantStatus || !strings.Contains(got, wantBody) {
		t.Errorf("%s %s = %d %q, want %d and a body containing %q", method, path, status, got, wantStatus, wantBody)
	}
}

func TestBuckets(t *testing.T) {
	fake := New()
	defer fake.Close()

	if _, exists := fake.Bucket("made"); exists {
		t.Error("bucket exists before it was created")
	}
	expect(t, fake, 404, "", http.MethodHead, "/made/", "")
	expect(t, fake, 404, "NoSuchBucket", http.MethodGet, "/made/?location=", "")

	expect(t, fake, 200, "", http.MethodPut, "/made/", "")
	expect(t, fake, 200, "", http.MethodHead, "/made/", "")
	expect(t, fake, 200, "LocationConstraint", http.MethodGet, "/made/?location=", "")

	if _, exists := fake.Bucket("made"); !exists {
		t.Error("the bucket that was made does not exist")
	}

	fake.DeleteBucket("made")
	expect(t, fake, 404, "NoSuchBucket", http.MethodGet, "/made/key", "")
}

func TestObjects(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")

	expect(t, fake, 404, "NoSuchBucket", http.MethodGet, "/other/key", "")
	expect(t, fake, 404, "NoSuchKey", http.MethodGet, "/b/dir/key", "")
	expect(t, fake, 200, "", http.MethodPut, "/b/dir/key", "one", "If-None-Match", "*")
	expect(t, fake, 412, "PreconditionFailed", http.MethodPut, "/b/dir/key", "two", "If-None-Match", "*")
	expect(t, fake, 200, "one", http.MethodGet, "/b/dir/key", "")
	expect(t, fake, 200, "", http.MethodPut, "/b/dir/key", "three")
	expect(t, fake, 200, "three", http.MethodGet, "/b/dir/key", "")

	fake.Put("b", "direct", []byte("put"))
	expect(t, fake, 200, "put", http.MethodGet, "/b/direct", "")

	bucket, _ := fake.Bucket("b")
	if string(bucket.Objects["dir/key"]) != "three" {
		t.Errorf("objects = %v, want dir/key to be \"three\"", bucket.Objects)
	}
}

func TestChunkedUpload(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")
	streaming := []string{"X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"}

	body := "5;chunk-signature=abc\r\nhello\r\n6;chunk-signature=def\r\n world\r\n0;chunk-signature=end\r\n\r\n"
	expect(t, fake, 200, "", http.MethodPut, "/b/key", body, streaming...)
	expect(t, fake, 200, "hello world", http.MethodGet, "/b/key", "")

	for name, broken := range map[string]string{
		"no chunk header end": "5;chunk-signature=abc",
		"size is not hex":     "zz;chunk-signature=abc\r\nhello\r\n",
		"chunk is cut off":    "5;chunk-signature=abc\r\nhel",
	} {
		status, got := do(t, fake, http.MethodPut, "/b/broken", broken, streaming...)
		if status != 400 || !strings.Contains(got, "IncompleteBody") {
			t.Errorf("%s: got %d %q, want 400 IncompleteBody", name, status, got)
		}
	}
}

func TestLoseAnswers(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")
	fake.LoseAnswers(func(r *http.Request) bool { return r.Method == http.MethodPut })

	request, _ := http.NewRequest(http.MethodPut, "http://"+fake.Endpoint()+"/b/key", strings.NewReader("stored"))
	if response, err := http.DefaultClient.Do(request); err == nil {
		t.Errorf("PUT got the answer %d, want a broken connection", response.StatusCode)
	}
	expect(t, fake, 200, "stored", http.MethodGet, "/b/key", "")

	fake.LoseAnswers(nil)
	expect(t, fake, 200, "", http.MethodPut, "/b/key", "again")
}

func TestIntercept(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")

	fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		WriteError(w, 503, "SlowDown")
		return true
	})
	expect(t, fake, 503, "<Code>SlowDown</Code>", http.MethodGet, "/b/key", "")
	expect(t, fake, 200, "", http.MethodPut, "/b/key", "data")

	fake.Intercept(nil)
	expect(t, fake, 200, "data", http.MethodGet, "/b/key", "")
}

// head sends a HEAD or GET request and returns the status and the headers of the answer.
func head(t *testing.T, fake *Server, method, path string) (int, http.Header, string) {
	t.Helper()
	request, _ := http.NewRequest(method, "http://"+fake.Endpoint()+path, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	content, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, string(content)
}

func TestHeadAndMetadata(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")

	expect(t, fake, 404, "NoSuchBucket", http.MethodPut, "/other/key", "data")
	expect(t, fake, 200, "", http.MethodPut, "/b/key", "data", "X-Amz-Meta-Nimbus-Attempt", "abc", "X-Other", "ignored")

	for _, method := range []string{http.MethodHead, http.MethodGet} {
		status, headers, body := head(t, fake, method, "/b/key")
		if status != 200 || headers.Get("X-Amz-Meta-Nimbus-Attempt") != "abc" || headers.Get("ETag") != `"etag-1"` || headers.Get("Content-Length") != "4" {
			t.Errorf("%s = %d with headers %v, want the metadata, the etag and the length", method, status, headers)
		}
		if wantBody := map[string]string{http.MethodHead: "", http.MethodGet: "data"}[method]; body != wantBody {
			t.Errorf("%s body = %q, want %q", method, body, wantBody)
		}
	}
	// The answer to HEAD never has a body, so a missing object and a missing bucket look the same
	for _, path := range []string{"/b/missing", "/other/key"} {
		if status, _, body := head(t, fake, http.MethodHead, path); status != 404 || body != "" {
			t.Errorf("HEAD %s = %d %q, want 404 without a body", path, status, body)
		}
	}

	bucket, _ := fake.Bucket("b")
	if got := bucket.Metadata["key"]; len(got) != 1 || got["Nimbus-Attempt"] != "abc" {
		t.Errorf("metadata = %v, want only Nimbus-Attempt", got)
	}

	if data, exists := fake.Object("b", "key"); !exists || string(data) != "data" {
		t.Errorf("Object = %q, %t, want the data", data, exists)
	}
	fake.Delete("b", "key")
	if _, exists := fake.Object("b", "key"); exists {
		t.Error("Object finds a deleted object")
	}
	expect(t, fake, 404, "NoSuchKey", http.MethodGet, "/b/key", "")
}

// If-Match stores only when the object still has the given etag, and every put gives a new one.
func TestIfMatch(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")

	expect(t, fake, 404, "NoSuchKey", http.MethodPut, "/b/key", "no object yet", "If-Match", `"etag-1"`)
	expect(t, fake, 200, "", http.MethodPut, "/b/key", "one")
	expect(t, fake, 412, "PreconditionFailed", http.MethodPut, "/b/key", "wrong etag", "If-Match", `"etag-7"`)
	expect(t, fake, 200, "", http.MethodPut, "/b/key", "two", "If-Match", `"etag-1"`)
	expect(t, fake, 412, "PreconditionFailed", http.MethodPut, "/b/key", "old etag", "If-Match", `"etag-1"`)
	expect(t, fake, 200, "two", http.MethodGet, "/b/key", "")

	if _, headers, _ := head(t, fake, http.MethodHead, "/b/key"); headers.Get("ETag") != `"etag-2"` {
		t.Errorf("etag after the second put = %s, want \"etag-2\"", headers.Get("ETag"))
	}
}

// A held put is not answered and not stored. When it is released it is carried out
// against what is stored then, so a create-only put that comes too late changes nothing.
func TestHoldPuts(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")
	fake.HoldPuts(func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/b/late") })

	for _, path := range []string{"/b/late-create", "/b/late-replace", "/b/late-loser"} {
		request, _ := http.NewRequest(http.MethodPut, "http://"+fake.Endpoint()+path, strings.NewReader("late"))
		if path != "/b/late-replace" {
			request.Header.Set("If-None-Match", "*")
		}
		if response, err := http.DefaultClient.Do(request); err == nil {
			t.Errorf("held PUT got the answer %d, want a broken connection", response.StatusCode)
		}
		expect(t, fake, 404, "NoSuchKey", http.MethodGet, path, "")
	}
	fake.HoldPuts(nil)
	expect(t, fake, 200, "", http.MethodPut, "/b/late-replace", "newer")
	expect(t, fake, 200, "", http.MethodPut, "/b/late-loser", "newer")

	if stored := fake.ReleaseHeld(); stored != 2 {
		t.Errorf("ReleaseHeld stored %d puts, want 2", stored)
	}
	expect(t, fake, 200, "late", http.MethodGet, "/b/late-create", "")
	expect(t, fake, 200, "late", http.MethodGet, "/b/late-replace", "")
	expect(t, fake, 200, "newer", http.MethodGet, "/b/late-loser", "")
	if stored := fake.ReleaseHeld(); stored != 0 {
		t.Errorf("a second ReleaseHeld stored %d puts, want none", stored)
	}
}

// A repeated create-only put stores the object and then fails on its own object.
func TestRepeatPuts(t *testing.T) {
	fake := New()
	defer fake.Close()
	fake.CreateBucket("b")
	fake.RepeatPuts(func(*http.Request) bool { return true })

	expect(t, fake, 412, "PreconditionFailed", http.MethodPut, "/b/created", "mine", "If-None-Match", "*")
	expect(t, fake, 200, "mine", http.MethodGet, "/b/created", "")
	expect(t, fake, 200, "", http.MethodPut, "/b/replaced", "twice")
	if _, headers, _ := head(t, fake, http.MethodHead, "/b/replaced"); headers.Get("ETag") != `"etag-3"` {
		t.Errorf("etag = %s, want the one of the third stored put", headers.Get("ETag"))
	}

	fake.RepeatPuts(nil)
	expect(t, fake, 200, "", http.MethodPut, "/b/once", "once", "If-None-Match", "*")
}
