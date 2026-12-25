package harness

import (
	"math"
	"strings"

	dto "github.com/prometheus/client_model/go"
)

// Names of the metrics in the contract, see devdocs/metrics.md.
const (
	RequestsTotal         = "nimbusdb_requests_total"
	RequestDuration       = "nimbusdb_request_duration_seconds"
	StorageDuration       = "nimbusdb_storage_operation_duration_seconds"
	PayloadBytes          = "nimbusdb_payload_bytes"
	QueuedRequests        = "nimbusdb_queued_requests"
	InFlightRequests      = "nimbusdb_in_flight_requests"
	DroppedMessages       = "nimbusdb_dropped_messages_total"
	NATSConnected         = "nimbusdb_nats_connected"
	NATSReconnects        = "nimbusdb_nats_reconnects_total"
	CacheHits             = "nimbusdb_cache_hits_total"
	CacheMisses           = "nimbusdb_cache_misses_total"
	CacheEvictions        = "nimbusdb_cache_evictions_total"
	CacheBytes            = "nimbusdb_cache_bytes"
	LineReadObjects       = "nimbusdb_line_read_objects_total"
	LineReadPages         = "nimbusdb_line_read_pages_total"
	LineEndSearches       = "nimbusdb_line_end_searches_total"
	ManifestWriteFailures = "nimbusdb_manifest_write_failures_total"
	UncacheableKeys       = "nimbusdb_uncacheable_keys_total"
	ReplyPermissionErrors = "nimbusdb_reply_permission_errors_total"
	BuildInfo             = "nimbusdb_build_info"
	ResidentMemory        = "process_resident_memory_bytes"
	CPUSeconds            = "process_cpu_seconds_total"
)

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

// UpTo returns how many observations of a histogram were not larger than one of its bounds.
//
// params:
//   - name: The metric name.
//   - labels: The labels that must match.
//   - bound: The upper bound of a bucket.
//
// return:
//   - float64: The number of observations over all matching series.
func (m Metrics) UpTo(name string, labels Labels, bound float64) float64 {
	total := 0.0
	for _, metric := range m.find(name, labels) {
		for _, bucket := range metric.GetHistogram().GetBucket() {
			if bucket.GetUpperBound() == bound {
				total += float64(bucket.GetCumulativeCount())
			}
		}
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
