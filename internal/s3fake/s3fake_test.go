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
	expect(t, fake, 404, "NoSuchBucket", http.MethodPut, "/made/?versioning=", "v")

	expect(t, fake, 200, "", http.MethodPut, "/made/", "")
	expect(t, fake, 200, "", http.MethodHead, "/made/", "")
	expect(t, fake, 200, "LocationConstraint", http.MethodGet, "/made/?location=", "")
	expect(t, fake, 200, "", http.MethodPut, "/made/?versioning=", "the versioning")
	expect(t, fake, 200, "", http.MethodPut, "/made/?lifecycle=", "the lifecycle")
	expect(t, fake, 200, "<Bucket><Name>made</Name></Bucket>", http.MethodGet, "/", "")

	bucket, exists := fake.Bucket("made")
	if !exists || bucket.Versioning != "the versioning" || bucket.Lifecycle != "the lifecycle" {
		t.Errorf("bucket = %+v (exists %t), want the configurations that were sent", bucket, exists)
	}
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
