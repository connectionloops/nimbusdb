package harness

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// httpClient keeps no idle connections, so a restarted server is never reached over a dead one.
var httpClient = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

// HTTP talks to the health, readiness and metrics endpoints of one server.
type HTTP struct {
	// BaseURL is the address without a path.
	BaseURL string

	// t is the running test.
	t testing.TB
}

// attempts is how often a request is tried that got no answer at all. On a busy machine the port forwarding of the
// container engine can lose a connection, which says nothing about the server.
const attempts = 3

// Do sends a request without a body.
//
// params:
//   - method: The HTTP method.
//   - path: The path, starting with a slash.
//
// return:
//   - int: The status code, 0 when the server cannot be reached.
//   - []byte: The response body.
//   - error: Why there is no response.
func (h *HTTP) Do(method, path string) (int, []byte, error) {
	request, err := http.NewRequest(method, h.BaseURL+path, nil)
	if err != nil {
		return 0, nil, err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	return response.StatusCode, body, err
}

// RawHead sends a HEAD request over a plain connection and returns what came after the headers, which must be nothing.
//
// params:
//   - path: The path, starting with a slash.
//
// return:
//   - int: The status code.
//   - string: Everything after the empty line that ends the headers.
func (h *HTTP) RawHead(path string) (int, string) {
	h.t.Helper()
	address, err := url.Parse(h.BaseURL)
	if err != nil {
		h.t.Fatalf("parse %s: %v", h.BaseURL, err)
	}
	conn, err := net.DialTimeout("tcp", address.Host, 5*time.Second)
	if err != nil {
		h.t.Fatalf("connect to %s: %v", address.Host, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "HEAD %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", path, address.Host); err != nil {
		h.t.Fatalf("send HEAD %s: %v", path, err)
	}
	answer, err := io.ReadAll(conn)
	if err != nil {
		h.t.Fatalf("read the answer to HEAD %s: %v", path, err)
	}
	head, rest, complete := strings.Cut(string(answer), "\r\n\r\n")
	fields := strings.Fields(head)
	if !complete || len(fields) < 2 {
		h.t.Fatalf("HEAD %s answered %q, which is not HTTP", path, answer)
	}
	status, _ := strconv.Atoi(fields[1])
	return status, rest
}

// ContentType returns what kind of document a GET answers to a client that names the kinds it understands.
//
// params:
//   - path: The path, starting with a slash.
//   - accept: The Accept header.
//
// return:
//   - string: The Content-Type header.
func (h *HTTP) ContentType(path, accept string) string {
	h.t.Helper()
	request, err := http.NewRequest(http.MethodGet, h.BaseURL+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	request.Header.Set("Accept", accept)
	response, err := httpClient.Do(request)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	_ = response.Body.Close()
	return response.Header.Get("Content-Type")
}

// Status returns the status code of a GET. It tries again when no answer comes.
//
// params:
//   - path: The path, starting with a slash.
//
// return:
//   - int: The status code, 0 when the server cannot be reached.
func (h *HTTP) Status(path string) int {
	for range attempts {
		if status, _, err := h.Do(http.MethodGet, path); err == nil {
			return status
		}
	}
	return 0
}

// IsReady reports whether the server says that it can take requests.
//
// return:
//   - bool: True when /ready answers 200.
func (h *HTTP) IsReady() bool { return h.Status("/ready") == http.StatusOK }

// IsNotReady reports whether the server says that it cannot take requests.
//
// return:
//   - bool: True when /ready answers 503.
func (h *HTTP) IsNotReady() bool { return h.Status("/ready") == http.StatusServiceUnavailable }

// IsAlive reports whether the server process answers.
//
// return:
//   - bool: True when /health answers 200.
func (h *HTTP) IsAlive() bool { return h.Status("/health") == http.StatusOK }

// Metrics scrapes and parses /metrics as it is now. Whatever follows a request has to be checked with WaitForMetrics.
//
// return:
//   - Metrics: All metric families at this moment.
func (h *HTTP) Metrics() Metrics {
	h.t.Helper()
	return h.WaitForMetrics("/metrics can be scraped", func(Metrics) error { return nil })
}

// metricsLimit is how long WaitForMetrics waits. Metrics follow a reply within milliseconds, the rest is for a busy
// machine.
const metricsLimit = 10 * time.Second

// WaitForMetrics scrapes until a check passes. A server may update its metrics just after a reply left, so whatever
// follows a request has to be checked this way.
//
// params:
//   - what: What is awaited, for the failure message.
//   - check: Returns nil once the metrics are right.
//
// return:
//   - Metrics: The scrape that passed.
func (h *HTTP) WaitForMetrics(what string, check func(Metrics) error) Metrics {
	h.t.Helper()
	var metrics Metrics
	Eventually(h.t, metricsLimit, what, func() error {
		var err error
		if metrics, err = h.Scrape(); err != nil {
			return err
		}
		return check(metrics)
	})
	return metrics
}

// Scrape scrapes and parses /metrics and leaves the reaction to the caller, who may be any goroutine.
//
// return:
//   - Metrics: All metric families at this moment.
//   - error: Why there are none.
func (h *HTTP) Scrape() (Metrics, error) {
	status, body, err := h.Do(http.MethodGet, "/metrics")
	if err != nil {
		return Metrics{}, err
	}
	if status != http.StatusOK {
		return Metrics{}, fmt.Errorf("/metrics answers %d", status)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(body))
	if err != nil {
		return Metrics{}, fmt.Errorf("/metrics is not valid Prometheus text: %w", err)
	}
	return Metrics{families: families}, nil
}
