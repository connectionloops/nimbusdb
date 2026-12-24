package health

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// client bounds every request, so that a hanging server fails a test instead of blocking it.
var client = &http.Client{Timeout: 5 * time.Second}

// startServer starts a server on a free port and stops it when the test ends.
func startServer(t *testing.T, ready func() bool, metrics http.Handler) *Server {
	t.Helper()
	server := NewServer(0, ready, metrics)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Shutdown(context.Background()) })
	return server
}

// urlOf returns the URL of a path on the server.
func urlOf(t *testing.T, server *Server, path string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	return "http://" + net.JoinHostPort("localhost", port) + path
}

// request sends a request and returns the status and body.
func request(t *testing.T, server *Server, method, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, urlOf(t, server, path), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// TestServer_Endpoints checks status and body for every endpoint and method.
func TestServer_Endpoints(t *testing.T) {
	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "some_metric 1")
	})
	tests := []struct {
		method string
		path   string
		ready  bool
		status int
		body   string // only checked for GET
	}{
		{"GET", "/health", true, 200, "OK"},
		{"HEAD", "/health", true, 200, ""},
		{"GET", "/health", false, 200, "OK"}, // alive, even if not ready
		{"POST", "/health", true, 405, ""},
		{"GET", "/ready", true, 200, "Ready"},
		{"HEAD", "/ready", true, 200, ""},
		{"GET", "/ready", false, 503, "Not Ready"},
		{"HEAD", "/ready", false, 503, ""},
		{"POST", "/ready", true, 405, ""},
		{"GET", "/metrics", false, 200, "some_metric 1"},
		{"HEAD", "/metrics", true, 200, ""},
		{"POST", "/metrics", true, 405, ""},
		{"GET", "/health/more", true, 404, "404 page not found\n"},
		{"GET", "/", true, 404, "404 page not found\n"},
	}
	var ready atomic.Bool
	server := startServer(t, ready.Load, metrics)
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			ready.Store(tt.ready) // one server for all cases: readiness is asked for on every request
			status, body := request(t, server, tt.method, tt.path)
			if status != tt.status {
				t.Errorf("status = %d, want %d", status, tt.status)
			}
			if tt.method == "GET" && body != tt.body {
				t.Errorf("body = %q, want %q", body, tt.body)
			}
		})
	}
}

// TestServer_StartFailsOnTakenPort checks that the port is bound before Start returns.
func TestServer_StartFailsOnTakenPort(t *testing.T) {
	first := startServer(t, func() bool { return true }, http.NotFoundHandler())
	second := NewServer(first.listener.Addr().(*net.TCPAddr).Port, func() bool { return true }, http.NotFoundHandler())
	if err := second.Start(); err == nil {
		_ = second.Shutdown(context.Background())
		t.Fatal("expected an error for a port that is taken")
	}
	if got := second.Addr(); got != "" {
		t.Errorf("Addr() of a server that is not running = %q", got)
	}
}

// TestServer_Shutdown checks that a stopped server does not accept connections.
func TestServer_Shutdown(t *testing.T) {
	server := startServer(t, func() bool { return true }, http.NotFoundHandler())
	request(t, server, "GET", "/health")
	if err := server.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	client.CloseIdleConnections()
	if resp, err := client.Get(urlOf(t, server, "/health")); err == nil {
		_ = resp.Body.Close()
		t.Error("the server still answers after Shutdown")
	}
}

// TestServer_ShutdownLimit checks that Shutdown gives up on a request that does not
// finish when its context ends, and waits for it otherwise.
func TestServer_ShutdownLimit(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := startServer(t, func() bool { return true }, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}))
	answered := make(chan error, 1)
	metricsURL := urlOf(t, server, "/metrics")
	go func() {
		resp, err := client.Get(metricsURL)
		if err == nil {
			_ = resp.Body.Close()
		}
		answered <- err
	}()
	<-started

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := server.Shutdown(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("Shutdown() = %v, want context.Canceled", err)
	}

	close(release)
	if err := <-answered; err != nil {
		t.Errorf("the running request was cut off: %v", err)
	}
	if err := server.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown() after the request finished: %v", err)
	}
}

// TestServer_ServeLogsFailures checks that an unexpected end is logged, and a normal one is not.
func TestServer_ServeLogsFailures(t *testing.T) {
	serve := func(t *testing.T, stop func(*Server)) string {
		var output bytes.Buffer
		previous := log.Logger
		t.Cleanup(func() { log.Logger = previous })
		log.Logger = zerolog.New(&output)

		listener, err := net.Listen("tcp", "localhost:0")
		if err != nil {
			t.Fatal(err)
		}
		server := NewServer(0, func() bool { return true }, http.NotFoundHandler())
		server.listener = listener
		stop(server)
		server.serve() // returns at once, because the server is already stopped
		return output.String()
	}

	failed := serve(t, func(s *Server) { _ = s.listener.Close() })
	if !strings.Contains(failed, "Health server failed") {
		t.Errorf("a failure must be logged, got %q", failed)
	}
	stopped := serve(t, func(s *Server) { _ = s.Shutdown(context.Background()) })
	if stopped != "" {
		t.Errorf("a normal shutdown must not be logged as a failure, got %q", stopped)
	}
}
