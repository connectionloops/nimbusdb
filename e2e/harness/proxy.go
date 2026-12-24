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
	"sync"
	"testing"
	"time"
)

// testHost is the name under which a server container reaches the test process.
const testHost = "e2e-test-host"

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
	// Containers on Linux reach the host over a bridge address; elsewhere a virtual machine forwards to the loopback.
	address := "127.0.0.1:0"
	if runtime.GOOS == "linux" {
		address = ":0"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		l.t.Fatalf("listen for the storage proxy: %v", err)
	}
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
}

// GateStorage puts an open gate in front of the storage, for servers that start afterwards. Other tests that use the
// same storage don't notice.
//
// return:
//   - *Gate: The gate. It opens when the test ends.
func (l *Lab) GateStorage() *Gate {
	l.t.Helper()
	gate := &Gate{}
	l.ProxyStorage(func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		// Go notices that the server hung up only once the body is read.
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if gate.pass(request.Context()) {
			forward(answer, request)
		}
	})
	l.t.Cleanup(gate.Open)
	return gate
}

// pass waits for the gate and reports whether the server is still interested.
func (g *Gate) pass(ctx context.Context) bool {
	g.mu.Lock()
	opened := g.opened
	if opened == nil {
		g.mu.Unlock()
		return true
	}
	g.waiting++
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.waiting--; g.mu.Unlock() }()
	select {
	case <-opened:
		return true
	case <-ctx.Done():
		return false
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
