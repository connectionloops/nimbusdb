package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// scrape returns what a Prometheus server would get from the handler.
func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	m.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("metrics handler answered %d", recorder.Code)
	}
	return recorder.Body.String()
}

// assertLines fails for every expected line that is not a whole line of the scrape.
func assertLines(t *testing.T, scraped string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains("\n"+scraped, "\n"+line+"\n") {
			t.Errorf("scrape has no line %q", line)
		}
	}
}

func newTestMetrics() *Metrics {
	return New(BuildInfo{Version: "1.2.3", Commit: "abc123", GoVersion: "go1.99"})
}

func TestNew_CommonSeriesExistAtZero(t *testing.T) {
	assertLines(t, scrape(t, newTestMetrics()),
		`nimbusdb_build_info{commit="abc123",goversion="go1.99",version="1.2.3"} 1`,
		`nimbusdb_requests_total{operation="write",status="200"} 0`,
		`nimbusdb_requests_total{operation="write",status="409"} 0`,
		`nimbusdb_requests_total{operation="write",status="503"} 0`,
		`nimbusdb_requests_total{operation="read",status="200"} 0`,
		`nimbusdb_requests_total{operation="read",status="404"} 0`,
		`nimbusdb_requests_total{operation="read",status="403"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="read",result="access_denied"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="write",result="invalid_name"} 0`,
		`nimbusdb_requests_total{operation="read",status="413"} 0`,
		`nimbusdb_requests_total{operation="read",status="500"} 0`,
		`nimbusdb_requests_total{operation="get_shard_count",status="200"} 0`,
		`nimbusdb_request_duration_seconds_count{operation="write"} 0`,
		`nimbusdb_request_duration_seconds_count{operation="read"} 0`,
		`nimbusdb_request_duration_seconds_count{operation="line_write"} 0`,
		`nimbusdb_request_duration_seconds_count{operation="line_read"} 0`,
		`nimbusdb_request_duration_seconds_count{operation="get_shard_count"} 0`,
		`nimbusdb_request_duration_seconds_count{operation="unknown"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="read",result="ok"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="read",result="not_found"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="read",result="too_large"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="write",result="unavailable"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="write",result="error"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="write_if_absent",result="already_exists"} 0`,
		`nimbusdb_payload_bytes_count{operation="write"} 0`,
		`nimbusdb_payload_bytes_count{operation="read"} 0`,
		`nimbusdb_queued_requests 0`,
		`nimbusdb_in_flight_requests 0`,
		`nimbusdb_dropped_messages_total 0`,
		`nimbusdb_nats_connected 0`,
		`nimbusdb_nats_reconnects_total 0`,
		`nimbusdb_requests_total{operation="line_write",status="200"} 0`,
		`nimbusdb_requests_total{operation="line_write",status="503"} 0`,
		`nimbusdb_requests_total{operation="line_read",status="200"} 0`,
		`nimbusdb_requests_total{operation="line_read",status="404"} 0`,
		`nimbusdb_payload_bytes_count{operation="line_write"} 0`,
		`nimbusdb_payload_bytes_count{operation="line_read"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="head",result="not_found"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="create",result="already_exists"} 0`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="replace",result="ok"} 0`,
		`nimbusdb_cache_hits_total{cache="point"} 0`,
		`nimbusdb_cache_misses_total{cache="point"} 0`,
		`nimbusdb_cache_evictions_total{cache="point"} 0`,
		`nimbusdb_cache_bytes{cache="point"} 0`,
		`nimbusdb_cache_hits_total{cache="manifest"} 0`,
		`nimbusdb_cache_misses_total{cache="manifest"} 0`,
		`nimbusdb_cache_evictions_total{cache="manifest"} 0`,
		`nimbusdb_cache_bytes{cache="manifest"} 0`,
		`nimbusdb_uncacheable_keys_total 0`,
		`nimbusdb_reply_permission_errors_total 0`,
		`nimbusdb_line_read_objects_total 0`,
		`nimbusdb_line_read_pages_total 0`,
		`nimbusdb_line_end_searches_total 0`,
		`nimbusdb_manifest_write_failures_total 0`,
	)
}

// The numbers of a cache are read from the cache at every scrape.
func TestSetCacheSource(t *testing.T) {
	m := newTestMetrics()
	stats := CacheStats{Hits: 1, Misses: 2, Evictions: 3, Bytes: 4}
	m.SetCacheSource(CachePoint, func() CacheStats { return stats })
	assertLines(t, scrape(t, m),
		`nimbusdb_cache_hits_total{cache="point"} 1`,
		`nimbusdb_cache_misses_total{cache="point"} 2`,
		`nimbusdb_cache_evictions_total{cache="point"} 3`,
		`nimbusdb_cache_bytes{cache="point"} 4`,
		`nimbusdb_cache_hits_total{cache="manifest"} 0`,
	)

	stats.Hits = 10
	m.SetCacheSource(CacheManifest, func() CacheStats { return CacheStats{Bytes: 99} })
	assertLines(t, scrape(t, m),
		`nimbusdb_cache_hits_total{cache="point"} 10`,
		`nimbusdb_cache_bytes{cache="manifest"} 99`,
	)
}

func TestNew_HasGoAndProcessCollectors(t *testing.T) {
	scraped := scrape(t, newTestMetrics())
	for _, name := range []string{"go_goroutines ", "process_start_time_seconds "} {
		if !strings.Contains(scraped, "\n"+name) {
			t.Errorf("scrape has no metric %q", name)
		}
	}
}

func TestNew_InstancesAreIndependent(t *testing.T) {
	first, second := newTestMetrics(), newTestMetrics()
	first.Queued.Inc()
	assertLines(t, scrape(t, first), `nimbusdb_queued_requests 1`)
	assertLines(t, scrape(t, second), `nimbusdb_queued_requests 0`)
}

func TestHistogramBuckets(t *testing.T) {
	scraped := scrape(t, newTestMetrics())
	for _, bound := range []string{"0.001", "0.0025", "0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "+Inf"} {
		assertLines(t, scraped, `nimbusdb_request_duration_seconds_bucket{operation="read",le="`+bound+`"} 0`)
		assertLines(t, scraped, `nimbusdb_storage_operation_duration_seconds_bucket{operation="read",result="ok",le="`+bound+`"} 0`)
	}
	for _, bound := range []string{"256", "1024", "4096", "16384", "65536", "262144", "1.048576e+06", "4.194304e+06", "8.388608e+06", "+Inf"} {
		assertLines(t, scraped, `nimbusdb_payload_bytes_bucket{operation="write",le="`+bound+`"} 0`)
	}
}

func TestObserve(t *testing.T) {
	m := newTestMetrics()
	m.ObserveRequest(OperationRead, 200, 3*time.Millisecond)
	m.ObserveRequest(OperationRead, 200, 30*time.Millisecond)
	m.ObserveRequest(OperationLineRead, 500, time.Millisecond)
	m.ObserveRequest(OperationUnknown, 418, time.Millisecond) // a code without a prepared label
	m.ObservePayload(OperationWrite, 300)
	m.ObserveStorage(StorageWriteIfAbsent, ResultAlreadyExists, 2*time.Second)
	m.Queued.Add(3)
	m.InFlight.Inc()
	m.NATSConnected.Set(1)
	m.NATSReconnects.Inc()

	assertLines(t, scrape(t, m),
		`nimbusdb_requests_total{operation="read",status="200"} 2`,
		`nimbusdb_requests_total{operation="line_read",status="500"} 1`,
		`nimbusdb_requests_total{operation="unknown",status="418"} 1`,
		`nimbusdb_request_duration_seconds_bucket{operation="read",le="0.0025"} 0`,
		`nimbusdb_request_duration_seconds_bucket{operation="read",le="0.005"} 1`,
		`nimbusdb_request_duration_seconds_bucket{operation="read",le="0.05"} 2`,
		`nimbusdb_request_duration_seconds_count{operation="read"} 2`,
		`nimbusdb_payload_bytes_bucket{operation="write",le="256"} 0`,
		`nimbusdb_payload_bytes_bucket{operation="write",le="1024"} 1`,
		`nimbusdb_payload_bytes_sum{operation="write"} 300`,
		`nimbusdb_storage_operation_duration_seconds_bucket{operation="write_if_absent",result="already_exists",le="1"} 0`,
		`nimbusdb_storage_operation_duration_seconds_bucket{operation="write_if_absent",result="already_exists",le="2.5"} 1`,
		`nimbusdb_queued_requests 3`,
		`nimbusdb_in_flight_requests 1`,
		`nimbusdb_nats_connected 1`,
		`nimbusdb_nats_reconnects_total 1`,
	)
}

func TestSetDroppedSource(t *testing.T) {
	m := newTestMetrics()
	dropped := 7
	m.SetDroppedSource(func() int { return dropped })
	assertLines(t, scrape(t, m), `nimbusdb_dropped_messages_total 7`)

	dropped = 9 // read again at the next scrape
	assertLines(t, scrape(t, m), `nimbusdb_dropped_messages_total 9`)
}

func TestStatusLabel(t *testing.T) {
	for status, want := range map[int]string{200: "200", 400: "400", 403: "403", 404: "404", 409: "409", 413: "413", 500: "500", 503: "503", 418: "418"} {
		if got := statusLabel(status); got != want {
			t.Errorf("statusLabel(%d) = %q, want %q", status, got, want)
		}
	}
}
