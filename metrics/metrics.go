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
	// ResultNotFound labels a missing object.
	ResultNotFound = "not_found"
	// ResultAlreadyExists labels a create-only write that lost to an existing object.
	ResultAlreadyExists = "already_exists"
	// ResultTooLarge labels an object that is too large to return.
	ResultTooLarge = "too_large"
	// ResultAccessDenied labels a call that the policy of the storage key does not allow.
	ResultAccessDenied = "access_denied"
	// ResultInvalidName labels an object name that storage does not accept.
	ResultInvalidName = "invalid_name"
	// ResultUnavailable labels storage that was unreachable, too busy or timed out.
	ResultUnavailable = "unavailable"
	// ResultError labels every other storage failure, also a missing bucket and refused credentials.
	ResultError = "error"
)

// Values of the "cache" label.
const (
	// CachePoint labels the cache of point objects.
	CachePoint = "point"
	// CacheManifest labels the cache of what is known about the ends of lines.
	CacheManifest = "manifest"
)

// CacheStats are the numbers of one cache at one moment.
type CacheStats struct {
	// Hits, Misses and Evictions count from the start of the process.
	Hits, Misses, Evictions uint64
	// Bytes is the memory the entries of the cache count at the moment.
	Bytes int64
}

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
	// cacheSources read the numbers of the caches, by the value of the "cache" label.
	cacheSources map[string]*atomic.Pointer[func() CacheStats]

	// Queued is the number of requests waiting in worker queues.
	Queued prometheus.Gauge
	// InFlight is the number of requests a worker is processing right now.
	InFlight prometheus.Gauge
	// NATSConnected is 1 while the NATS connection is up and 0 otherwise.
	NATSConnected prometheus.Gauge
	// UncacheableKeys counts the keys whose point object is no longer cached because
	// a write to them ended without a definite answer.
	UncacheableKeys prometheus.Counter
	// LineReadObjects counts the objects sent by line reads.
	LineReadObjects prometheus.Counter
	// LineReadPages counts the pages of line reads that a line reader has ended,
	// whatever their final status.
	LineReadPages prometheus.Counter
	// LineEndSearches counts how often the end of a line had to be searched in the object store.
	LineEndSearches prometheus.Counter
	// ManifestWriteFailures counts the manifests that could not be written.
	ManifestWriteFailures prometheus.Counter
	// ReplyPermissionErrors counts the replies NATS refused because the server
	// was not allowed to publish them.
	ReplyPermissionErrors prometheus.Counter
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
		UncacheableKeys: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "nimbusdb_uncacheable_keys_total",
			Help: "Keys whose point object is no longer cached because a write to them had no definite outcome.",
		}),
		LineReadObjects: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "nimbusdb_line_read_objects_total",
			Help: "Objects sent by line reads.",
		}),
		LineReadPages: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "nimbusdb_line_read_pages_total",
			Help: "Pages of line reads ended by a line reader, whatever their final status.",
		}),
		LineEndSearches: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "nimbusdb_line_end_searches_total",
			Help: "Searches for the end of a line in the object store.",
		}),
		ManifestWriteFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "nimbusdb_manifest_write_failures_total",
			Help: "Manifests of lines that could not be written. A manifest is only a hint, so nothing is lost.",
		}),
		ReplyPermissionErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "nimbusdb_reply_permission_errors_total",
			Help: "Replies NATS refused because the reply subject is not in the publish permission of the server's NATS user.",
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
		m.UncacheableKeys, m.LineReadObjects, m.LineReadPages, m.LineEndSearches,
		m.ManifestWriteFailures, m.ReplyPermissionErrors,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	m.registerCaches()
	m.createCommonSeries()
	return m
}

// registerCaches creates the metrics of the caches. Their values are read from the
// caches themselves when the metrics are collected, see SetCacheSource.
func (m *Metrics) registerCaches() {
	m.cacheSources = make(map[string]*atomic.Pointer[func() CacheStats])
	for _, name := range []string{CachePoint, CacheManifest} {
		source := &atomic.Pointer[func() CacheStats]{}
		m.cacheSources[name] = source
		read := func() CacheStats {
			if stats := source.Load(); stats != nil {
				return (*stats)()
			}
			return CacheStats{}
		}
		labels := prometheus.Labels{"cache": name}
		m.registry.MustRegister(
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "nimbusdb_cache_hits_total", Help: "Lookups that found their entry in the cache.", ConstLabels: labels,
			}, func() float64 { return float64(read().Hits) }),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "nimbusdb_cache_misses_total", Help: "Lookups that did not find their entry in the cache.", ConstLabels: labels,
			}, func() float64 { return float64(read().Misses) }),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "nimbusdb_cache_evictions_total", Help: "Entries removed from the cache to make room.", ConstLabels: labels,
			}, func() float64 { return float64(read().Evictions) }),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "nimbusdb_cache_bytes", Help: "Memory the entries of the cache count against its budget.", ConstLabels: labels,
			}, func() float64 { return float64(read().Bytes) }),
		)
	}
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
		for _, status := range []int{200, 400, 404, 409, 413, 500, 503} {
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

// SetCacheSource tells the metrics where to read the numbers of a cache.
// It can be called at any time; until then the cache reports zero.
//
// params:
//   - name: CachePoint or CacheManifest
//   - read: Returns the current numbers of the cache. It is called on every scrape.
func (m *Metrics) SetCacheSource(name string, read func() CacheStats) {
	m.cacheSources[name].Store(&read)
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
	case 404:
		return "404"
	case 409:
		return "409"
	case 413:
		return "413"
	case 500:
		return "500"
	case 503:
		return "503"
	default:
		return strconv.Itoa(status)
	}
}
