package harness

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"runtime"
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
