package harness

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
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

// Status returns the status code of a GET.
//
// params:
//   - path: The path, starting with a slash.
//
// return:
//   - int: The status code, 0 when the server cannot be reached.
func (h *HTTP) Status(path string) int {
	status, _, err := h.Do(http.MethodGet, path)
	if err != nil {
		return 0
	}
	return status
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

// Metrics scrapes and parses /metrics and ends the test when that fails. Inside a check that is repeated, use
// WaitForMetrics instead, which tolerates a failed scrape.
//
// return:
//   - Metrics: All metric families at this moment.
func (h *HTTP) Metrics() Metrics {
	h.t.Helper()
	metrics, err := h.Scrape()
	if err != nil {
		h.t.Fatalf("scrape metrics: %v", err)
	}
	return metrics
}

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
	Eventually(h.t, 5*time.Second, what, func() error {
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

// Metrics is one scrape.
type Metrics struct {
	// families holds the parsed metrics by name.
	families map[string]*dto.MetricFamily
}

// Labels selects one series of a metric.
type Labels map[string]string

// Has reports whether a series exists.
//
// params:
//   - name: The metric name.
//   - labels: The labels that must match. Other labels of the series are ignored.
//
// return:
//   - bool: True when at least one series matches.
func (m Metrics) Has(name string, labels Labels) bool { return len(m.find(name, labels)) > 0 }

// Type returns the type of a metric as declared to Prometheus.
//
// params:
//   - name: The metric name.
//
// return:
//   - string: counter, gauge, histogram, summary or untyped, or empty when there is no such metric.
func (m Metrics) Type(name string) string {
	family := m.families[name]
	if family == nil {
		return ""
	}
	return strings.ToLower(family.GetType().String())
}

// Value returns a counter or gauge, or how many observations a histogram has. Several matching series are added up and
// a missing series counts as zero, just like in a Prometheus query.
//
// params:
//   - name: The metric name.
//   - labels: The labels that must match.
//
// return:
//   - float64: The value.
func (m Metrics) Value(name string, labels Labels) float64 {
	total := 0.0
	for _, metric := range m.find(name, labels) {
		switch {
		case metric.Counter != nil:
			total += metric.Counter.GetValue()
		case metric.Gauge != nil:
			total += metric.Gauge.GetValue()
		case metric.Histogram != nil:
			total += float64(metric.Histogram.GetSampleCount())
		default:
			total += metric.Untyped.GetValue()
		}
	}
	return total
}

// Sum returns the sum of all observations of a histogram.
//
// params:
//   - name: The metric name.
//   - labels: The labels that must match.
//
// return:
//   - float64: The sum over all matching series.
func (m Metrics) Sum(name string, labels Labels) float64 {
	total := 0.0
	for _, metric := range m.find(name, labels) {
		total += metric.GetHistogram().GetSampleSum()
	}
	return total
}

// Buckets returns the finite upper bounds of a histogram.
//
// params:
//   - name: The metric name.
//
// return:
//   - []float64: The bounds in ascending order.
func (m Metrics) Buckets(name string) []float64 {
	series := m.find(name, nil)
	if len(series) == 0 {
		return nil
	}
	var bounds []float64
	for _, bucket := range series[0].GetHistogram().GetBucket() {
		if bound := bucket.GetUpperBound(); !math.IsInf(bound, 1) {
			bounds = append(bounds, bound)
		}
	}
	return bounds
}

// LabelValues lists the values a label takes over all series of a metric.
//
// params:
//   - name: The metric name.
//   - label: The label name.
//
// return:
//   - map[string]bool: The set of values.
func (m Metrics) LabelValues(name, label string) map[string]bool {
	values := map[string]bool{}
	for _, metric := range m.find(name, nil) {
		for _, pair := range metric.GetLabel() {
			if pair.GetName() == label {
				values[pair.GetValue()] = true
			}
		}
	}
	return values
}

// LabelNames lists the label names used by a metric.
//
// params:
//   - name: The metric name.
//
// return:
//   - map[string]bool: The set of label names.
func (m Metrics) LabelNames(name string) map[string]bool {
	names := map[string]bool{}
	for _, metric := range m.find(name, nil) {
		for _, pair := range metric.GetLabel() {
			names[pair.GetName()] = true
		}
	}
	return names
}

// find returns the series of a metric whose labels include all the given ones.
func (m Metrics) find(name string, labels Labels) []*dto.Metric {
	family := m.families[name]
	if family == nil {
		return nil
	}
	var found []*dto.Metric
	for _, metric := range family.GetMetric() {
		matched := 0
		for _, pair := range metric.GetLabel() {
			if value, wanted := labels[pair.GetName()]; wanted && value == pair.GetValue() {
				matched++
			}
		}
		if matched == len(labels) {
			found = append(found, metric)
		}
	}
	return found
}
