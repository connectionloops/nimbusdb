// Package health serves the HTTP endpoints for liveness, readiness and metrics.
package health

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	// HealthPath answers 200 as long as the process is alive
	HealthPath = "/health"

	// ReadinessPath answers 200 when this instance can take requests, 503 otherwise
	ReadinessPath = "/ready"

	// MetricsPath serves the metrics
	MetricsPath = "/metrics"
)

// Server is the HTTP server for health, readiness and metrics.
type Server struct {
	// httpServer holds the routes and timeouts.
	httpServer *http.Server

	// listener is the bound port. Nil until Start succeeds.
	listener net.Listener
}

// NewServer creates a server. Call Start to make it listen.
//
// params:
//   - port: Port number to listen on. 0 picks a free one, see Addr.
//   - ready: Reports whether this instance can take requests. Called from several goroutines.
//   - metrics: The handler for MetricsPath.
//
// return:
//   - *Server: The server, not listening yet.
func NewServer(port int, ready func() bool, metrics http.Handler) *Server {
	// A GET pattern also matches HEAD, and the mux answers 405 to all other methods
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+HealthPath, handleHealth)
	mux.HandleFunc("GET "+ReadinessPath, func(w http.ResponseWriter, _ *http.Request) {
		handleReadiness(w, ready())
	})
	mux.Handle("GET "+MetricsPath, metrics)

	return &Server{httpServer: &http.Server{
		Addr:         fmt.Sprintf(":%d", port),
		Handler:      mux,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}}
}

// Start binds the port and serves requests in the background. Binding happens before
// it returns, so that a port that is already taken fails the startup.
//
// return:
//   - error: An error if the port could not be bound.
func (s *Server) Start() error {
	listener, err := net.Listen("tcp", s.httpServer.Addr)
	if err != nil {
		return fmt.Errorf("failed to start health server: %w", err)
	}
	s.listener = listener
	log.Info().Str("address", s.Addr()).Msg("Health server started")
	go s.serve()
	return nil
}

// serve answers requests until Shutdown is called.
func (s *Server) serve() {
	if err := s.httpServer.Serve(s.listener); !errors.Is(err, http.ErrServerClosed) {
		log.Error().Err(err).Msg("Health server failed")
	}
}

// Addr returns the address the server listens on, e.g. "[::]:8080".
//
// return:
//   - string: The address, or an empty string if the server has not been started.
func (s *Server) Addr() string {
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Shutdown stops listening and waits for running requests to finish.
//
// params:
//   - ctx: Limits the wait.
//
// return:
//   - error: An error if requests were still running when ctx ended.
func (s *Server) Shutdown(ctx context.Context) error {
	if err := s.httpServer.Shutdown(ctx); err != nil {
		return fmt.Errorf("failed to stop health server: %w", err)
	}
	return nil
}

// handleHealth handles the /health endpoint.
func handleHealth(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, "OK")
}

// handleReadiness handles the /ready endpoint.
func handleReadiness(w http.ResponseWriter, ready bool) {
	if ready {
		respond(w, http.StatusOK, "Ready")
	} else {
		respond(w, http.StatusServiceUnavailable, "Not Ready")
	}
}

// respond writes a plain text response. A write error only means that the client is
// gone, so there is nothing to do about it.
func respond(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}
