// Package metrics holds the Prometheus metrics of NimbusDb.
// All metrics live in a registry owned by a Metrics value, so nothing is global
// and tests can create as many independent instances as they like.
package metrics

import (
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Values of the "operation" label on request metrics.
// The set is fixed so a client cannot create new time series by sending odd headers.
const (
	// OperationWrite labels point writes (type 0).
	OperationWrite = "write"
	// OperationRead labels point reads (type 1).
	OperationRead = "read"
	// OperationLineWrite labels line writes (type 2).
	OperationLineWrite = "line_write"
	// OperationLineRead labels line reads (type 3).
	OperationLineRead = "line_read"
	// OperationGetShardCount labels shard count requests.
	OperationGetShardCount = "get_shard_count"
	// OperationUnknown labels requests whose type header is missing or not known.
	OperationUnknown = "unknown"
)

// Values of the "operation" label on the storage metric.
const (
	// StorageRead labels a read of one object.
	StorageRead = "read"
	// StorageWrite labels an unconditional write.
	StorageWrite = "write"
	// StorageWriteIfAbsent labels a create-only write.
	StorageWriteIfAbsent = "write_if_absent"
	// StorageHead labels a request that only asks whether an object exists.
	StorageHead = "head"
	// StorageCreate labels the create-only write of a line object.
	StorageCreate = "create"
	// StorageReplace labels the write of a manifest, which is stored only if the
	// manifest is still the one that was read before.
	StorageReplace = "replace"
)

// Values of the "result" label on the storage metric.
const (
	// ResultOK labels a storage call that succeeded.
	ResultOK = "ok"
	// ResultNotFound labels a missing object or bucket.
	ResultNotFound = "not_found"
	// ResultAlreadyExists labels a create-only write that lost to an existing object.
	ResultAlreadyExists = "already_exists"
	// ResultTooLarge labels an object that is too large to return.
	ResultTooLarge = "too_large"
	// ResultAccessDenied labels a bucket or object the storage key may not use.
	ResultAccessDenied = "access_denied"
	// ResultInvalidName labels an object name that storage does not accept.
	ResultInvalidName = "invalid_name"
	// ResultUnavailable labels storage that was unreachable, too busy or timed out.
	ResultUnavailable = "unavailable"
	// ResultError labels every other storage failure.
	ResultError = "error"
)

// durationBuckets are the histogram buckets, in seconds, of every duration metric.
func durationBuckets() []float64 {
	return []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}
}

// sizeBuckets are the histogram buckets, in bytes, of the payload metric (256 B to 8 MiB).
func sizeBuckets() []float64 {
	return []float64{256, 1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20, 8 << 20}
}

// BuildInfo describes the running binary. It becomes the labels of nimbusdb_build_info.
type BuildInfo struct {
	// Version is the release version, for example "v1.4.0" or "dev".
	Version string
	// Commit is the git commit the binary was built from.
	Commit string
	// GoVersion is the Go toolchain the binary was built with.
	GoVersion string
}

// Metrics owns the Prometheus registry of one NimbusDb process and every metric in it.
// All methods are safe for concurrent use.
type Metrics struct {
	// registry holds all collectors below plus the Go and process collectors.
	registry *prometheus.Registry
	// requests counts answered requests by operation and status code.
	requests *prometheus.CounterVec
	// requestDuration measures the time from receipt of a request to its reply.
	requestDuration *prometheus.HistogramVec
	// storageDuration measures single calls to object storage.
	storageDuration *prometheus.HistogramVec
	// payloadBytes measures the object sizes written and read.
	payloadBytes *prometheus.HistogramVec
	// droppedSource reads the number of messages nats.go dropped so far.
	// It is nil until SetDroppedSource is called.
	droppedSource atomic.Pointer[func() int]

	// Queued is the number of requests waiting in worker queues.
	Queued prometheus.Gauge
	// InFlight is the number of requests a worker is processing right now.
	InFlight prometheus.Gauge
	// NATSConnected is 1 while the NATS connection is up and 0 otherwise.
	NATSConnected prometheus.Gauge
	// NATSReconnects counts successful reconnects to NATS.
	NATSReconnects prometheus.Counter
}

// New creates the metrics of one process and registers them in a fresh registry.
// The common series are created up front so they are visible at zero before the first request.
//
// params:
//   - info: Version details of the running binary, exported as nimbusdb_build_info.
//
// return:
//   - *Metrics: The ready to use metrics.
func New(info BuildInfo) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "nimbusdb_requests_total",
			Help: "Requests answered, by operation and reply status.",
		}, []string{"operation", "status"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "nimbusdb_request_duration_seconds",
			Help:    "Time from receipt of a request to its reply.",
			Buckets: durationBuckets(),
		}, []string{"operation"}),
		storageDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "nimbusdb_storage_operation_duration_seconds",
			Help:    "Duration of single object storage calls, by operation and result.",
			Buckets: durationBuckets(),
		}, []string{"operation", "result"}),
		payloadBytes: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "nimbusdb_payload_bytes",
			Help:    "Size of objects written and of objects returned by reads.",
			Buckets: sizeBuckets(),
		}, []string{"operation"}),
		Queued: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "nimbusdb_queued_requests",
			Help: "Requests waiting in worker queues.",
		}),
		InFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "nimbusdb_in_flight_requests",
			Help: "Requests being processed by a worker.",
		}),
		NATSConnected: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "nimbusdb_nats_connected",
			Help: "1 while connected to NATS, 0 otherwise.",
		}),
		NATSReconnects: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "nimbusdb_nats_reconnects_total",
			Help: "Successful reconnects to NATS.",
		}),
	}
	dropped := prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "nimbusdb_dropped_messages_total",
		Help: "Messages dropped by the NATS client because a subscription was too slow.",
	}, m.dropped)
	buildInfo := prometheus.NewGauge(prometheus.GaugeOpts{
		Name:        "nimbusdb_build_info",
		Help:        "Always 1; the labels describe the running binary.",
		ConstLabels: prometheus.Labels{"version": info.Version, "commit": info.Commit, "goversion": info.GoVersion},
	})
	buildInfo.Set(1)

	m.registry.MustRegister(
		m.requests, m.requestDuration, m.storageDuration, m.payloadBytes,
		m.Queued, m.InFlight, m.NATSConnected, m.NATSReconnects, dropped, buildInfo,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	m.createCommonSeries()
	return m
}

// createCommonSeries touches the label combinations seen in normal operation,
// so dashboards and alerts find them at zero instead of finding nothing.
func (m *Metrics) createCommonSeries() {
	operations := []string{
		OperationWrite, OperationRead, OperationLineWrite, OperationLineRead,
		OperationGetShardCount, OperationUnknown,
	}
	for _, operation := range operations {
		m.requestDuration.WithLabelValues(operation)
	}
	for _, operation := range []string{OperationWrite, OperationRead, OperationLineWrite, OperationLineRead} {
		m.payloadBytes.WithLabelValues(operation)
		for _, status := range []int{200, 400, 403, 404, 409, 413, 500, 503} {
			m.requests.WithLabelValues(operation, statusLabel(status))
		}
	}
	m.requests.WithLabelValues(OperationGetShardCount, statusLabel(200))

	results := []string{
		ResultOK, ResultNotFound, ResultAlreadyExists, ResultTooLarge,
		ResultAccessDenied, ResultInvalidName, ResultUnavailable, ResultError,
	}
	for _, operation := range []string{StorageRead, StorageWrite, StorageWriteIfAbsent, StorageHead, StorageCreate, StorageReplace} {
		for _, result := range results {
			m.storageDuration.WithLabelValues(operation, result)
		}
	}
}

// ObserveRequest records one answered request.
//
// params:
//   - operation: One of the Operation constants.
//   - status: The status code sent in the reply.
//   - duration: The time from receipt of the request to its reply.
func (m *Metrics) ObserveRequest(operation string, status int, duration time.Duration) {
	m.requests.WithLabelValues(operation, statusLabel(status)).Inc()
	m.requestDuration.WithLabelValues(operation).Observe(duration.Seconds())
}

// ObservePayload records the size of an object that was written or returned by a read.
//
// params:
//   - operation: OperationWrite or OperationRead.
//   - size: The object size in bytes.
func (m *Metrics) ObservePayload(operation string, size int) {
	m.payloadBytes.WithLabelValues(operation).Observe(float64(size))
}

// ObserveStorage records one call to object storage.
//
// params:
//   - operation: One of the Storage constants.
//   - result: One of the Result constants.
//   - duration: How long the call took.
func (m *Metrics) ObserveStorage(operation, result string, duration time.Duration) {
	m.storageDuration.WithLabelValues(operation, result).Observe(duration.Seconds())
}

// SetDroppedSource tells the metrics where to read the number of messages the NATS
// client has dropped. The count lives in nats.go, so it is read at scrape time
// instead of being copied into a counter.
//
// params:
//   - read: Returns the total number of dropped messages so far.
func (m *Metrics) SetDroppedSource(read func() int) {
	m.droppedSource.Store(&read)
}

// dropped returns the current value of nimbusdb_dropped_messages_total.
func (m *Metrics) dropped() float64 {
	read := m.droppedSource.Load()
	if read == nil {
		return 0
	}
	return float64((*read)())
}

// Handler returns the HTTP handler that serves the metrics in the Prometheus text format.
//
// return:
//   - http.Handler: The handler to mount at /metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// statusLabel returns the text of a status code for use as a label value.
// The codes NimbusDb sends are listed so the hot path does not allocate.
func statusLabel(status int) string {
	switch status {
	case 200:
		return "200"
	case 400:
		return "400"
	case 403:
		return "403"
	case 404:
		return "404"
	case 409:
		return "409"
	case 413:
		return "413"
	case 500:
		return "500"
	case 501:
		return "501"
	case 503:
		return "503"
	default:
		return strconv.Itoa(status)
	}
}
