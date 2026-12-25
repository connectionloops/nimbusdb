// Package s3fake is a small in-memory S3 server for tests.
// It speaks just enough of the S3 protocol for what NimbusDb does through minio-go:
// list buckets, create a bucket, and get, head and put objects with their user metadata,
// including conditional puts (If-None-Match: * and If-Match). It can also fail in the
// ways that matter for writes: lose an answer, let a put arrive late, or apply a put twice. Tests of several packages share it, which is why it is not a _test file.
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

// Bucket is a copy of the content of one bucket.
type Bucket struct {
	// Objects maps object names to their content.
	Objects map[string][]byte
	// Metadata maps object names to their user metadata. The names of the metadata
	// are in the canonical form of HTTP headers without the prefix, such as "Nimbus-Attempt".
	Metadata map[string]map[string]string
}

// object is one stored object.
type object struct {
	// data is the content.
	data []byte
	// etag changes with every put, also when the content stays the same.
	etag string
	// metadata is the user metadata, from the X-Amz-Meta- headers of the put.
	metadata map[string]string
}

// put is an object PUT request as far as the fake cares about it.
type put struct {
	bucketName, key string
	data            []byte
	// ifNoneMatch and ifMatch are the conditions of the request, empty if not set.
	ifNoneMatch, ifMatch string
	metadata             map[string]string
}

// metadataPrefix is how the headers of user metadata begin.
const metadataPrefix = "X-Amz-Meta-"

// Server is a fake S3 server listening on a local port.
type Server struct {
	// http is the listening test server.
	http *httptest.Server
	// mu guards the fields below.
	mu sync.Mutex
	// buckets maps bucket names to the objects of the bucket by name.
	buckets map[string]map[string]*object
	// puts counts the stored puts. The etags are made from it.
	puts int
	// intercept, if set, sees every request first.
	intercept func(w http.ResponseWriter, r *http.Request) bool
	// loseAnswer, if set, selects requests that are carried out but never answered.
	loseAnswer func(r *http.Request) bool
	// hold, if set, selects object puts that are not answered and only arrive later.
	hold func(r *http.Request) bool
	// held are the puts that have not arrived yet, in the order they were sent.
	held []put
	// repeat, if set, selects object puts that are carried out twice.
	repeat func(r *http.Request) bool
}

// New starts a fake S3 server without buckets. Call Close when done.
//
// return:
//   - *Server: The running server
func New() *Server {
	s := &Server{buckets: make(map[string]map[string]*object)}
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
	s.buckets[name] = make(map[string]*object)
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
	s.store(put{bucketName: bucketName, key: key, data: data})
}

// Object returns the content of one object.
//
// params:
//   - bucketName: The name of an existing bucket
//   - key: The object name
//
// return:
//   - []byte: The content
//   - bool: True if the object exists
func (s *Server) Object(bucketName, key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, exists := s.buckets[bucketName][key]
	if !exists {
		return nil, false
	}
	return stored.data, true
}

// Delete removes an object directly, without going through HTTP.
//
// params:
//   - bucketName: The name of an existing bucket
//   - key: The object name
func (s *Server) Delete(bucketName, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.buckets[bucketName], key)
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
	snapshot := Bucket{Objects: make(map[string][]byte), Metadata: make(map[string]map[string]string)}
	for key, stored := range bucket {
		snapshot.Objects[key] = stored.data
		snapshot.Metadata[key] = stored.metadata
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

// HoldPuts makes the selected object puts arrive late: the fake closes the connection
// without an answer and without storing anything, and keeps the put until ReleaseHeld.
// This is a request that is stuck somewhere on the way while its sender has given up.
//
// params:
//   - selected: Returns true for puts to hold. Nil removes it.
func (s *Server) HoldPuts(selected func(r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = selected
}

// ReleaseHeld lets the held puts arrive now, in the order they were sent. Each is
// carried out like any put: its conditions are checked against what is stored by now.
//
// return:
//   - int: The number of puts that were stored
func (s *Server) ReleaseHeld() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := 0
	for _, late := range s.held {
		if _, code := s.store(late); code == "" {
			stored++
		}
	}
	s.held = nil
	return stored
}

// RepeatPuts makes the fake carry out the selected object puts twice and answer with
// the result of the second time, like a proxy that sends a request again after it
// lost the first answer.
//
// params:
//   - selected: Returns true for puts to repeat. Nil removes it.
func (s *Server) RepeatPuts(selected func(r *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repeat = selected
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
		var hangUp func()
		w, hangUp = dropAnswer(w)
		defer hangUp()
	}

	bucketName, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	body, err := readBody(r)
	if err != nil {
		WriteError(w, http.StatusBadRequest, "IncompleteBody")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	bucket, bucketExists := s.buckets[bucketName]
	switch {
	case bucketName == "":
		s.listBuckets(w)
	case key == "":
		s.serveBucket(w, r, bucketName)
	case r.Method == http.MethodPut:
		s.putObject(w, r, newPut(r, bucketName, key, body))
	case !bucketExists:
		writeObjectError(w, r, http.StatusNotFound, "NoSuchBucket")
	default:
		getObject(w, r, bucket[key])
	}
}

// dropAnswer takes the connection of a request away from the HTTP server, so that
// no answer is sent on it.
//
// return:
//   - http.ResponseWriter: A writer that swallows whatever is written as the answer
//   - func(): Closes the connection. To be called when the request has been handled,
//     because its body is read from the same connection.
func dropAnswer(w http.ResponseWriter) (http.ResponseWriter, func()) {
	// The test server speaks HTTP/1.1, where taking the connection always works
	connection, _, _ := w.(http.Hijacker).Hijack()
	return httptest.NewRecorder(), func() { _ = connection.Close() }
}

// listBuckets answers GET /.
func (s *Server) listBuckets(w http.ResponseWriter) {
	var names strings.Builder
	for name := range s.buckets {
		names.WriteString("<Bucket><Name>" + name + "</Name></Bucket>")
	}
	_, _ = fmt.Fprintf(w, `<ListAllMyBucketsResult><Buckets>%s</Buckets></ListAllMyBucketsResult>`, names.String())
}

// serveBucket answers bucket operations: create, exists and location.
func (s *Server) serveBucket(w http.ResponseWriter, r *http.Request, name string) {
	_, exists := s.buckets[name]
	query := r.URL.Query()
	switch {
	case r.Method == http.MethodPut && len(query) == 0:
		s.buckets[name] = make(map[string]*object)
	case !exists:
		WriteError(w, http.StatusNotFound, "NoSuchBucket")
	case query.Has("location"):
		_, _ = io.WriteString(w, `<LocationConstraint></LocationConstraint>`)
	}
	// Everything else is HEAD on an existing bucket, answered with an empty 200.
}

// newPut collects what the fake needs from an object PUT request.
func newPut(r *http.Request, bucketName, key string, body []byte) put {
	request := put{
		bucketName: bucketName, key: key, data: body,
		ifNoneMatch: r.Header.Get("If-None-Match"), ifMatch: strings.Trim(r.Header.Get("If-Match"), `"`),
		metadata: make(map[string]string),
	}
	for name, values := range r.Header {
		if strings.HasPrefix(name, metadataPrefix) {
			request.metadata[strings.TrimPrefix(name, metadataPrefix)] = values[0]
		}
	}
	return request
}

// putObject answers an object PUT, with the faults the test has asked for.
// The caller holds the lock.
func (s *Server) putObject(w http.ResponseWriter, r *http.Request, request put) {
	if s.hold != nil && s.hold(r) {
		s.held = append(s.held, request)
		_, hangUp := dropAnswer(w)
		hangUp()
		return
	}
	if s.repeat != nil && s.repeat(r) {
		s.store(request)
	}
	etag, code := s.store(request)
	switch code {
	case "":
		w.Header().Set("ETag", `"`+etag+`"`)
	case "PreconditionFailed":
		WriteError(w, http.StatusPreconditionFailed, code)
	default:
		WriteError(w, http.StatusNotFound, code)
	}
}

// store carries out a put. "If-None-Match: *" stores only if there is no object yet,
// "If-Match" only if the object still has the given etag. The caller holds the lock.
//
// return:
//   - etag: The etag of the stored object
//   - code: The S3 error code if nothing was stored, empty otherwise
func (s *Server) store(request put) (etag, code string) {
	bucket, bucketExists := s.buckets[request.bucketName]
	if !bucketExists {
		return "", "NoSuchBucket"
	}
	existing, exists := bucket[request.key]
	switch {
	case request.ifNoneMatch == "*" && exists:
		return "", "PreconditionFailed"
	case request.ifMatch != "" && !exists:
		return "", "NoSuchKey"
	case request.ifMatch != "" && request.ifMatch != existing.etag:
		return "", "PreconditionFailed"
	}
	s.puts++
	etag = fmt.Sprintf("etag-%d", s.puts)
	bucket[request.key] = &object{data: request.data, etag: etag, metadata: request.metadata}
	return etag, ""
}

// getObject answers GET and HEAD of an object, nil if there is none.
func getObject(w http.ResponseWriter, r *http.Request, stored *object) {
	if stored == nil {
		writeObjectError(w, r, http.StatusNotFound, "NoSuchKey")
		return
	}
	for name, value := range stored.metadata {
		w.Header().Set(metadataPrefix+name, value)
	}
	w.Header().Set("ETag", `"`+stored.etag+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(stored.data)))
	w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
	if r.Method != http.MethodHead {
		_, _ = w.Write(stored.data)
	}
}

// writeObjectError writes an S3 error for an object request. The answer to HEAD has
// no body, so there the status is all a client gets.
func writeObjectError(w http.ResponseWriter, r *http.Request, status int, code string) {
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return
	}
	WriteError(w, status, code)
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
