package harness

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"runtime"
	"slices"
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

// Gate holds back the storage requests of the servers behind it, like a storage that accepts connections and never
// answers.
type Gate struct {
	// mu guards the fields below.
	mu sync.Mutex
	// opened is closed when the gate opens. It is nil while the gate is open.
	opened chan struct{}
	// waiting counts the requests that are held back.
	waiting int
	// arrived and passed count the requests for each path, by method: those that came to the gate, and those that went on
	// to the storage.
	arrived, passed map[string]int
}

// GateStorage puts an open gate in front of the storage, for servers that start afterwards. Other tests that use the
// same storage don't notice.
//
// return:
//   - *Gate: The gate. It opens when the test ends.
func (l *Lab) GateStorage() *Gate {
	l.t.Helper()
	gate := &Gate{arrived: map[string]int{}, passed: map[string]int{}}
	l.ProxyStorage(func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		// Go notices that the server hung up only once the body is read.
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if gate.pass(request.Context(), request.Method+" "+request.URL.Path) {
			forward(answer, request)
		}
	})
	l.t.Cleanup(gate.Open)
	return gate
}

// pass waits for the gate and reports whether the server is still interested.
func (g *Gate) pass(ctx context.Context, request string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.arrived[request]++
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
		return false
	}
	g.passed[request]++
	return true
}

// Arrived returns how many requests for an object have come to the gate so far, whether or not they went through. The
// server cannot hide them, unlike what it counts itself.
//
// params:
//   - method: GET for reads, PUT for writes.
//   - bucket: The bucket.
//   - file: The object, without a leading slash.
//
// return:
//   - int: The number of requests.
func (g *Gate) Arrived(method, bucket, file string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.arrived[method+" /"+bucket+"/"+file]
}

// Requests lists every request for an object that has come to the gate, in no particular order.
//
// params:
//   - bucket: The bucket.
//   - file: The object, without a leading slash.
//
// return:
//   - []string: The methods, one per request.
func (g *Gate) Requests(bucket, file string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var methods []string
	for request, count := range g.arrived {
		if method, path, _ := strings.Cut(request, " "); path == "/"+bucket+"/"+file {
			methods = append(methods, slices.Repeat([]string{method}, count)...)
		}
	}
	return methods
}

// Passed returns how many requests for an object have reached the storage behind the gate.
//
// params:
//   - method: GET for reads, PUT for writes.
//   - bucket: The bucket.
//   - file: The object, without a leading slash.
//
// return:
//   - int: The number of requests.
func (g *Gate) Passed(method, bucket, file string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.passed[method+" /"+bucket+"/"+file]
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
