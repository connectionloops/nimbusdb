// Package s3fake is a small in-memory S3 server for tests.
// It speaks just enough of the S3 protocol for what NimbusDb does through minio-go:
// list buckets, create and configure a bucket, and get and put objects, including
// create-only puts. Tests of several packages share it, which is why it is not a _test file.
// It does not check request signatures.
package s3fake

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
)

// Bucket is the content and configuration of one bucket.
type Bucket struct {
	// Objects maps object names to their content.
	Objects map[string][]byte
	// Versioning is the last versioning configuration sent for the bucket (XML), or empty.
	Versioning string
	// Lifecycle is the last lifecycle configuration sent for the bucket (XML), or empty.
	Lifecycle string
}

// Server is a fake S3 server listening on a local port.
type Server struct {
	// http is the listening test server.
	http *httptest.Server
	// mu guards the fields below.
	mu sync.Mutex
	// buckets maps bucket names to buckets.
	buckets map[string]*Bucket
	// intercept, if set, sees every request first.
	intercept func(w http.ResponseWriter, r *http.Request) bool
	// loseAnswer, if set, selects requests that are carried out but never answered.
	loseAnswer func(r *http.Request) bool
}

// New starts a fake S3 server without buckets. Call Close when done.
//
// return:
//   - *Server: The running server
func New() *Server {
	s := &Server{buckets: make(map[string]*Bucket)}
	s.http = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Close stops the server.
func (s *Server) Close() {
	s.http.Close()
}

// Endpoint returns the address of the server in the form minio-go expects.
//
// return:
//   - string: host:port without a scheme
func (s *Server) Endpoint() string {
	return strings.TrimPrefix(s.http.URL, "http://")
}

// CreateBucket adds an empty bucket.
//
// params:
//   - name: The bucket name
func (s *Server) CreateBucket(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buckets[name] = &Bucket{Objects: make(map[string][]byte)}
}

// Put stores an object directly, without going through HTTP.
//
// params:
//   - bucketName: The name of an existing bucket
//   - key: The object name
//   - data: The object content
func (s *Server) Put(bucketName, key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buckets[bucketName].Objects[key] = data
}

// Bucket returns a copy of the state of a bucket.
//
// params:
//   - name: The bucket name
//
// return:
//   - Bucket: The bucket; its Objects map is nil if the bucket does not exist
//   - bool: True if the bucket exists
func (s *Server) Bucket(name string) (Bucket, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, ok := s.buckets[name]
	if !ok {
		return Bucket{}, false
	}
	snapshot := Bucket{Objects: make(map[string][]byte), Versioning: bucket.Versioning, Lifecycle: bucket.Lifecycle}
	for key, data := range bucket.Objects {
		snapshot.Objects[key] = data
	}
	return snapshot, true
}

// Intercept installs a function that sees every request before the fake handles it.
// Tests use it to inject failures, to block requests and to count them.
//
// params:
//   - intercept: Returns true if it has written the response itself. Nil removes it.
func (s *Server) Intercept(intercept func(w http.ResponseWriter, r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intercept = intercept
}

// LoseAnswers makes the fake carry out the selected requests and then close the
// connection without an answer, like a network that fails at the worst moment.
//
// params:
//   - selected: Returns true for requests whose answer gets lost. Nil removes it.
func (s *Server) LoseAnswers(selected func(r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseAnswer = selected
}

// WriteError writes an S3 error response.
//
// params:
//   - w: The response to write to
//   - status: The HTTP status code
//   - code: The S3 error code, for example "NoSuchKey"
func WriteError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>fake %s</Message></Error>`, code, code)
}

// serve routes one request: "/" lists buckets,
// "/bucket/" is a bucket operation and "/bucket/key" an object operation (path-style addressing).
func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	intercept, loseAnswer := s.intercept, s.loseAnswer
	s.mu.Unlock()
	if intercept != nil && intercept(w, r) {
		return
	}
	if loseAnswer != nil && loseAnswer(r) {
		// The request is handled as usual, but its answer goes nowhere.
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			defer func() { _ = connection.Close() }()
		}
		w = httptest.NewRecorder()
	}

	bucketName, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	body, err := readBody(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "IncompleteBody")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	bucket := s.buckets[bucketName]
	switch {
	case bucketName == "":
		s.listBuckets(w)
	case key == "":
		s.serveBucket(w, r, bucketName, body)
	case bucket == nil:
		WriteError(w, http.StatusNotFound, "NoSuchBucket")
	case r.Method == http.MethodPut:
		putObject(w, r, bucket, key, body)
	default:
		getObject(w, bucket, key)
	}
}

// listBuckets answers GET /.
func (s *Server) listBuckets(w http.ResponseWriter) {
	var names strings.Builder
	for name := range s.buckets {
		names.WriteString("<Bucket><Name>" + name + "</Name></Bucket>")
	}
	_, _ = fmt.Fprintf(w, `<ListAllMyBucketsResult><Buckets>%s</Buckets></ListAllMyBucketsResult>`, names.String())
}

// serveBucket answers bucket operations: create, exists, location, versioning and lifecycle.
func (s *Server) serveBucket(w http.ResponseWriter, r *http.Request, name string, body []byte) {
	bucket := s.buckets[name]
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodPut && len(query) == 0:
		s.buckets[name] = &Bucket{Objects: make(map[string][]byte)}
	case bucket == nil:
		WriteError(w, http.StatusNotFound, "NoSuchBucket")
	case r.Method == http.MethodPut && query.Has("versioning"):
		bucket.Versioning = string(body)
	case r.Method == http.MethodPut && query.Has("lifecycle"):
		bucket.Lifecycle = string(body)
	case query.Has("location"):
		_, _ = io.WriteString(w, `<LocationConstraint></LocationConstraint>`)
	}
	// Everything else is HEAD on an existing bucket, answered with an empty 200.
}

// putObject stores an object. "If-None-Match: *" makes the put create-only.
func putObject(w http.ResponseWriter, r *http.Request, bucket *Bucket, key string, body []byte) {
	if _, exists := bucket.Objects[key]; exists && r.Header.Get("If-None-Match") == "*" {
		WriteError(w, http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}
	bucket.Objects[key] = body
}

// getObject returns an object.
func getObject(w http.ResponseWriter, bucket *Bucket, key string) {
	data, exists := bucket.Objects[key]
	if !exists {
		WriteError(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
	_, _ = w.Write(data)
}

// readBody returns the request body. minio-go sends object data over plain HTTP in the
// "aws-chunked" encoding, where every chunk carries a signature; this is undone here.
func readBody(r *http.Request) ([]byte, error) {
	if !strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		return io.ReadAll(r.Body)
	}

	var body []byte
	reader := bufio.NewReader(r.Body)
	for {
		// A chunk is "<size in hex>;chunk-signature=<signature>\r\n<data>\r\n".
		// A chunk of size zero ends the body.
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		sizeText, _, _ := strings.Cut(strings.TrimSpace(header), ";")
		size, err := strconv.ParseInt(sizeText, 16, 64)
		if err != nil {
			return nil, err
		}
		if size == 0 {
			return body, nil
		}
		chunk := make([]byte, size+2)
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return nil, err
		}
		body = append(body, chunk[:size]...)
	}
}
