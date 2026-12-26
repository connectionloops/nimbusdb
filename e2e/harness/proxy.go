package harness

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// testHost is the name under which a server container reaches the test process.
const testHost = "e2e-test-host"

// listenForContainers opens a free port that containers reach under the name testHost.
func listenForContainers(t testing.TB) net.Listener {
	t.Helper()
	// Containers on Linux reach the host over a bridge address; elsewhere a virtual machine forwards to the loopback.
	address := "127.0.0.1:0"
	if runtime.GOOS == "linux" {
		address = ":0"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatalf("listen for a proxy: %v", err)
	}
	return listener
}

// StorageProxy is an HTTP proxy in the test process, between NimbusDb and the storage. It lets a test decide what NimbusDb
// gets to see of the storage, request by request.
type StorageProxy struct {
	// port is where the proxy listens.
	port int
}

// Intercept handles one request to the storage. The function forward passes the request on and gives its answer to the
// server, unless answer is replaced by another writer such as httptest.NewRecorder().
type Intercept func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc)

// ProxyStorage puts a proxy in front of the storage for every server that starts afterwards. Direct access by the test
// is not affected.
//
// params:
//   - intercept: Handles each request. It may run for several requests at the same time.
func (l *Lab) ProxyStorage(intercept Intercept) {
	l.t.Helper()
	listener := listenForContainers(l.t)
	target := &url.URL{Scheme: "http", Host: l.endpoints.S3Endpoint}
	// The Host header stays as NimbusDb sent it, because the S3 signature covers it.
	forward := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target); r.Out.Host = r.In.Host }}
	server := &http.Server{
		Handler: http.HandlerFunc(func(answer http.ResponseWriter, request *http.Request) {
			intercept(answer, request, forward.ServeHTTP)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = server.Serve(listener) }()
	l.t.Cleanup(func() { _ = server.Close() })
	l.proxy = &StorageProxy{port: listener.Addr().(*net.TCPAddr).Port}
}

// StorageRequest is one request to the storage, as it came to the gate.
type StorageRequest struct {
	// Method is GET, HEAD or PUT.
	Method string
	// Path is /{bucket}/{key}.
	Path string
	// IfNoneMatch and IfMatch are the conditions of a write, or empty.
	IfNoneMatch, IfMatch string
}

// Gate stands between the servers behind it and the storage. It writes down every request, can hold all of them back, like
// a storage that accepts connections and never answers, and can treat single requests in a special way.
type Gate struct {
	// mu guards the fields below.
	mu sync.Mutex
	// opened is closed when the gate opens. It is nil while the gate is open.
	opened chan struct{}
	// waiting counts the requests that are held back.
	waiting int
	// arrived lists the requests that came to the gate, in order.
	arrived []StorageRequest
	// passed counts the requests that went on to the storage, by method and path.
	passed map[string]int
	// treatments are the special cases, the oldest first.
	treatments []*treatment
}

// treatment handles some requests instead of the storage.
type treatment struct {
	// method and path select the requests. A path that ends with * selects all that start like it.
	method, path string
	// left is how many more requests it takes, or negative when there is no limit.
	left int
	// handle answers the request.
	handle Intercept
}

// matches reports whether the treatment is for this request.
func (t *treatment) matches(request StorageRequest) bool {
	start, open := strings.CutSuffix(t.path, "*")
	return t.left != 0 && t.method == request.Method && (request.Path == t.path || open && strings.HasPrefix(request.Path, start))
}

// GateStorage puts an open gate in front of the storage, for servers that start afterwards. Other tests that use the
// same storage don't notice.
//
// return:
//   - *Gate: The gate. It opens when the test ends.
func (l *Lab) GateStorage() *Gate {
	l.t.Helper()
	gate := &Gate{passed: map[string]int{}}
	l.ProxyStorage(gate.intercept)
	l.t.Cleanup(gate.Open)
	return gate
}

// intercept takes one request through the gate.
func (g *Gate) intercept(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
	// Go notices that the server hung up only once the body is read.
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	handle, pass := g.pass(request.Context(), StorageRequest{
		Method: request.Method, Path: request.URL.Path,
		IfNoneMatch: request.Header.Get("If-None-Match"), IfMatch: request.Header.Get("If-Match"),
	})
	switch {
	case !pass:
	case handle != nil:
		handle(answer, request, forward)
	default:
		forward(answer, request)
	}
}

// pass waits for the gate and reports whether the server is still interested, and who handles the request if not the
// storage.
func (g *Gate) pass(ctx context.Context, request StorageRequest) (Intercept, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.arrived = append(g.arrived, request)
	if opened := g.opened; opened != nil {
		g.waiting++
		g.mu.Unlock()
		select {
		case <-opened:
		case <-ctx.Done():
		}
		g.mu.Lock()
		g.waiting--
	}
	// When both happened, the server is no longer interested.
	if ctx.Err() != nil {
		return nil, false
	}
	for _, special := range g.treatments {
		if special.matches(request) {
			special.left--
			return special.handle, true
		}
	}
	g.passed[request.Method+" "+request.Path]++
	return nil, true
}

// Arrived returns how many requests for a key have come to the gate so far, whether or not they went through. The
// server cannot hide them, unlike what it counts itself.
//
// params:
//   - method: GET, HEAD or PUT.
//   - bucket: The bucket.
//   - key: The key in the bucket, see Point, LineFile and Manifest.
//
// return:
//   - int: The number of requests.
func (g *Gate) Arrived(method, bucket, key string) int {
	count := 0
	for _, request := range g.Requests(bucket, key) {
		if request.Method == method {
			count++
		}
	}
	return count
}

// Requests lists the requests that have come to the gate, in order.
//
// params:
//   - bucket: The bucket.
//   - key: The key in the bucket. When it ends with *, all keys that start like it.
//
// return:
//   - []StorageRequest: The requests.
func (g *Gate) Requests(bucket, key string) []StorageRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	path, open := strings.CutSuffix("/"+bucket+"/"+key, "*")
	var found []StorageRequest
	for _, request := range g.arrived {
		if request.Path == path || open && strings.HasPrefix(request.Path, path) {
			found = append(found, request)
		}
	}
	return found
}

// Forget empties the list of requests, so that a test sees only what follows.
func (g *Gate) Forget() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.arrived, g.passed = nil, map[string]int{}
}

// Passed returns how many requests for a key have reached the storage behind the gate.
//
// params:
//   - method: GET, HEAD or PUT.
//   - bucket: The bucket.
//   - key: The key in the bucket.
//
// return:
//   - int: The number of requests.
func (g *Gate) Passed(method, bucket, key string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.passed[method+" /"+bucket+"/"+key]
}

// Always is the number of requests for a treatment that never ends.
const Always = -1

// Treat lets a function handle requests for a key instead of the storage. Treatments are tried in the order in which they
// were added.
//
// params:
//   - method: GET, HEAD or PUT.
//   - bucket: The bucket.
//   - key: The key in the bucket. When it ends with *, all keys that start like it.
//   - times: How many requests it handles, or Always.
//   - handle: Handles each request, for example LoseAnswer.
func (g *Gate) Treat(method, bucket, key string, times int, handle Intercept) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.treatments = append(g.treatments, &treatment{method: method, path: "/" + bucket + "/" + key, left: times, handle: handle})
}

// Cure removes all treatments.
func (g *Gate) Cure() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.treatments = nil
}

// Answer is a treatment: the request does not reach the storage and gets an S3 error.
//
// params:
//   - status: The HTTP status.
//   - code: The S3 error code.
//
// return:
//   - Intercept: The treatment.
func Answer(status int, code string) Intercept {
	return func(answer http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
		answer.Header().Set("Content-Type", "application/xml")
		answer.WriteHeader(status)
		_, _ = fmt.Fprintf(answer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>treated</Message></Error>`, code)
	}
}

// Delay is a treatment: the storage gets the request a little later.
//
// params:
//   - pause: How much later.
//
// return:
//   - Intercept: The treatment.
func Delay(pause time.Duration) Intercept {
	return func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		select {
		case <-time.After(pause):
			forward(answer, request)
		case <-request.Context().Done():
		}
	}
}

// Hold is a treatment: the request waits until a channel is closed.
//
// params:
//   - release: The channel.
//
// return:
//   - Intercept: The treatment.
func Hold(release <-chan struct{}) Intercept {
	return func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		select {
		case <-release:
			forward(answer, request)
		case <-request.Context().Done():
		}
	}
}

// LoseAnswer is a treatment: the storage does what it is asked, but the connection breaks before its answer arrives.
//
// params:
//   - t: The running test.
//
// return:
//   - Intercept: The treatment.
func LoseAnswer(t testing.TB) Intercept {
	return func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		lost := httptest.NewRecorder()
		forward(lost, request)
		if lost.Code != http.StatusOK {
			t.Errorf("the storage answered %s %s with %d, so there was nothing to lose", request.Method, request.URL.Path, lost.Code)
		}
		DropConnection(t, answer)
	}
}

// Repeat is a treatment: the storage gets the request twice and the server only the second answer, as from a proxy that
// tries again by itself.
//
// return:
//   - Intercept: The treatment.
func Repeat() Intercept {
	return func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		body, _ := io.ReadAll(request.Body)
		request.Body = io.NopCloser(bytes.NewReader(body))
		forward(httptest.NewRecorder(), request)
		request.Body = io.NopCloser(bytes.NewReader(body))
		forward(answer, request)
	}
}

// Stray is a treatment: the server gets an answer at once, and the storage gets the request a little later.
//
// params:
//   - pause: How much later.
//   - landed: Gets a call when the storage has dealt with the request.
//   - respond: Answers the server, for example Answer, or breaks the connection.
//
// return:
//   - Intercept: The treatment.
func Stray(pause time.Duration, landed func(), respond Intercept) Intercept {
	return func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		body, _ := io.ReadAll(request.Body)
		again := request.Clone(context.Background())
		again.Body = io.NopCloser(bytes.NewReader(body))
		time.AfterFunc(pause, func() {
			defer landed()
			forward(httptest.NewRecorder(), again)
		})
		respond(answer, request, forward)
	}
}

// LateRequest is a request that got stuck in the network. The server has long given up when it reaches the storage.
type LateRequest struct {
	// caught is closed when the request is here.
	caught chan struct{}
	// land passes it on. It is set when caught is closed.
	land func() int
}

// Postpone catches the next request for a key. The server gets no answer, so it runs into its deadline.
//
// params:
//   - method: GET, HEAD or PUT.
//   - bucket: The bucket.
//   - key: The key in the bucket.
//
// return:
//   - *LateRequest: The request, once it has come.
func (g *Gate) Postpone(method, bucket, key string) *LateRequest {
	return g.catch(method, bucket, key, func(_ http.ResponseWriter, request *http.Request) { <-request.Context().Done() })
}

// Detour catches the next request for a key and breaks its connection at once. The request is still on its way, and a server
// that sends it again must not take the second one for the only one.
//
// params:
//   - t: The running test.
//   - method: GET, HEAD or PUT.
//   - bucket: The bucket.
//   - key: The key in the bucket.
//
// return:
//   - *LateRequest: The request, once it has come.
func (g *Gate) Detour(t testing.TB, method, bucket, key string) *LateRequest {
	return g.catch(method, bucket, key, func(answer http.ResponseWriter, _ *http.Request) { DropConnection(t, answer) })
}

// catch keeps the next request for a key and lets a function deal with the server that waits for the answer.
func (g *Gate) catch(method, bucket, key string, respond func(http.ResponseWriter, *http.Request)) *LateRequest {
	late := &LateRequest{caught: make(chan struct{})}
	g.Treat(method, bucket, key, 1, func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		body, _ := io.ReadAll(request.Body)
		late.land = func() int {
			again := request.Clone(context.Background())
			again.Body = io.NopCloser(bytes.NewReader(body))
			answer := httptest.NewRecorder()
			forward(answer, again)
			return answer.Code
		}
		close(late.caught)
		respond(answer, request)
	})
	return late
}

// Land lets the request reach the storage now.
//
// params:
//   - t: The running test, which fails when the request has never come.
//
// return:
//   - int: The status that the storage answers.
func (l *LateRequest) Land(t testing.TB) int {
	t.Helper()
	select {
	case <-l.caught:
		return l.land()
	case <-time.After(replyTimeout):
		t.Fatal("the request that should be late never came")
		return 0
	}
}

// Close holds back all requests from now on.
func (g *Gate) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.opened == nil {
		g.opened = make(chan struct{})
	}
}

// Open lets all requests pass, also those that wait.
func (g *Gate) Open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.opened != nil {
		close(g.opened)
		g.opened = nil
	}
}

// Waiting returns how many storage requests are held back right now, which is how many the server has in progress.
//
// return:
//   - int: The number of requests.
func (g *Gate) Waiting() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.waiting
}

// DropConnection ends the connection of a request without any answer, like a network failure does.
//
// params:
//   - t: The running test.
//   - answer: The writer of the request.
func DropConnection(t testing.TB, answer http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(answer).Hijack()
	if err != nil {
		t.Errorf("drop the connection: %v", err)
		return
	}
	_ = conn.Close()
}

// NATSProxy passes on the connection between a server and NATS. It can hold back what NATS sends, so that a test decides
// when the messages on the way arrive.
type NATSProxy struct {
	// port is where the proxy listens.
	port int
	// mu guards released.
	mu sync.Mutex
	// released is closed when the messages may go on. It is nil while nothing is held back.
	released chan struct{}
}

// ProxyNATS puts a proxy in front of NATS for every server that starts afterwards. The connections of the test itself
// are not affected.
//
// return:
//   - *NATSProxy: The proxy. It holds nothing back until Hold is called, and no longer when the test ends.
func (l *Lab) ProxyNATS() *NATSProxy {
	l.t.Helper()
	target, err := url.Parse(l.endpoints.NATSURL)
	if err != nil {
		l.t.Fatalf("address of NATS: %v", err)
	}
	listener := listenForContainers(l.t)
	l.nats = &NATSProxy{port: listener.Addr().(*net.TCPAddr).Port}
	go l.nats.serve(listener, target.Host)
	l.t.Cleanup(func() { _ = listener.Close() })
	l.t.Cleanup(l.nats.Release)
	return l.nats
}

// serve accepts connections until the listener is closed, and connects each of them to NATS.
func (p *NATSProxy) serve(listener net.Listener, target string) {
	for {
		server, err := listener.Accept()
		if err != nil {
			return
		}
		upstream, err := net.Dial("tcp", target)
		if err != nil {
			_ = server.Close()
			continue
		}
		go func() {
			_, _ = io.Copy(upstream, server)
			_ = upstream.Close()
		}()
		go func() {
			_, _ = io.Copy(heldWriter{server, p}, upstream)
			_ = server.Close()
		}()
	}
}

// heldWriter writes to a server once the proxy lets it.
type heldWriter struct {
	// Writer is the connection of the server.
	io.Writer
	// proxy decides when.
	proxy *NATSProxy
}

// Write waits while the proxy holds back messages.
func (w heldWriter) Write(data []byte) (int, error) {
	w.proxy.mu.Lock()
	released := w.proxy.released
	w.proxy.mu.Unlock()
	if released != nil {
		<-released
	}
	return w.Writer.Write(data)
}

// Hold keeps back everything that NATS sends to the server from now on. The other direction stays open.
func (p *NATSProxy) Hold() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released == nil {
		p.released = make(chan struct{})
	}
}

// Release sends on what was held back, in order, and holds nothing back any more.
func (p *NATSProxy) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.released != nil {
		close(p.released)
		p.released = nil
	}
}
