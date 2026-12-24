package functional

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/nats-io/nats.go"
)

// Names of the metrics in the contract.
const (
	requests        = "nimbusdb_requests_total"
	requestDuration = "nimbusdb_request_duration_seconds"
	storageDuration = "nimbusdb_storage_operation_duration_seconds"
	payloadBytes    = "nimbusdb_payload_bytes"
	queued          = "nimbusdb_queued_requests"
	inFlight        = "nimbusdb_in_flight_requests"
	dropped         = "nimbusdb_dropped_messages_total"
	connected       = "nimbusdb_nats_connected"
	reconnects      = "nimbusdb_nats_reconnects_total"
	buildInfo       = "nimbusdb_build_info"
)

// TestMetricsBeforeTheFirstRequest proves that dashboards and alerts find their series on a fresh server.
func TestMetricsBeforeTheFirstRequest(t *testing.T) {
	t.Parallel()
	metrics := harness.NewLab(t).StartServer(nil).HTTP.Metrics()

	for _, operation := range []string{"read", "write"} {
		series := harness.Labels{"operation": operation, "status": "200"}
		if !metrics.Has(requests, series) || metrics.Value(requests, series) != 0 {
			t.Errorf("%s%v must exist and be zero", requests, series)
		}
	}
	for name, want := range map[string]float64{queued: 0, inFlight: 0, dropped: 0, connected: 1, reconnects: 0} {
		if !metrics.Has(name, nil) || metrics.Value(name, nil) != want {
			t.Errorf("%s must exist and be %v, got %v", name, want, metrics.Value(name, nil))
		}
	}
	if names := metrics.LabelNames(buildInfo); !names["version"] || !names["commit"] || metrics.Value(buildInfo, nil) != 1 {
		t.Errorf("%s must be 1 and name version and commit, has labels %v", buildInfo, slices.Sorted(maps.Keys(names)))
	}
	if metrics.Value("process_resident_memory_bytes", nil) <= 0 {
		t.Error("process_resident_memory_bytes is missing or zero")
	}
	// A fresh process may not have used a whole clock tick of CPU time yet, so zero is fine here.
	if !metrics.Has("process_cpu_seconds_total", nil) {
		t.Error("process_cpu_seconds_total is missing")
	}
}

// TestEveryRequestIsCounted sends one request of each kind and checks exactly which series move.
func TestEveryRequestIsCounted(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	db := lab.StartServer(nil).Connect()
	bucket := db.NewBucket()
	db.Storage.Put(bucket, "exists", harness.RandomBytes(300))
	db.Storage.Put(bucket, "big", make([]byte, db.Conn.MaxPayload()+1))

	type step struct {
		// name describes the request.
		name string
		// send performs it.
		send func(db *harness.DB)
		// operation and status are the labels of the request metrics.
		operation, status string
		// storageOperation and result are the labels of the storage metric, empty when the storage must not be asked.
		storageOperation, result string
		// payload is the expected growth of the payload sum, or -1 when the contract does not define it.
		payload float64
	}
	for _, step := range []step{
		{"write", func(db *harness.DB) { db.Write(bucket, "new", make([]byte, 700)).Succeeds() },
			"write", "200", "write", "ok", 700},
		{"create", func(db *harness.DB) { db.Write(bucket, "created", make([]byte, 50), harness.CreateOnly()).Succeeds() },
			"write", "200", "write_if_absent", "ok", 50},
		{"create existing", func(db *harness.DB) {
			db.Write(bucket, "exists", nil, harness.CreateOnly()).FailsWith(harness.Conflict)
		}, "write", "409", "write_if_absent", "already_exists", -1},
		{"write to a missing bucket", func(db *harness.DB) {
			db.Write("nimbus-e2e-missing", "f", nil).FailsWith(harness.NotFound)
		}, "write", "404", "write", "not_found", -1},
		{"read", func(db *harness.DB) { db.Read(bucket, "exists") }, "read", "200", "read", "ok", 300},
		{"read a missing object", func(db *harness.DB) { db.Read(bucket, "missing").FailsWith(harness.NotFound) },
			"read", "404", "read", "not_found", -1},
		{"read a large object", func(db *harness.DB) { db.Read(bucket, "big").FailsWith(harness.TooLarge) },
			"read", "413", "read", "too_large", -1},
		{"name only the storage rejects", func(db *harness.DB) {
			db.Write(bucket, strings.Repeat("s", 256), nil).FailsWith(harness.BadRequest)
		}, "write", "400", "write", "invalid_name", -1},
		{"invalid read", func(db *harness.DB) { db.Read(bucket, "..").FailsWith(harness.BadRequest) },
			"read", "400", "", "", -1},
		{"invalid write", func(db *harness.DB) { db.Write(bucket, "a//b", nil).FailsWith(harness.BadRequest) },
			"write", "400", "", "", -1},
		{"collection write", func(db *harness.DB) {
			db.Write(bucket, "c", nil, harness.With("type", harness.TypeCollectionWrite)).FailsWith(harness.NotImplemented)
		}, "collection_write", "501", "", "", -1},
		{"collection read", func(db *harness.DB) {
			db.Read(bucket, "c", harness.With("type", harness.TypeCollectionRead)).FailsWith(harness.NotImplemented)
		}, "collection_read", "501", "", "", -1},
		{"unknown type", func(db *harness.DB) {
			db.Read(bucket, "f", harness.With("type", "surprise")).FailsWith(harness.BadRequest)
		}, "unknown", "400", "", "", -1},
		{"shard count", func(db *harness.DB) { db.ShardCount() }, "get_shard_count", "200", "", "", -1},
	} {
		t.Run(step.name, func(t *testing.T) {
			db := db.For(t)
			before := db.HTTP.Metrics()
			step.send(db)
			request := harness.Labels{"operation": step.operation, "status": step.status}
			operation := harness.Labels{"operation": step.operation}
			storage := harness.Labels{"operation": step.storageOperation, "result": step.result}
			// The server may count a request just after its reply left, so give it a moment.
			harness.Eventually(t, 2*time.Second, "the metrics have moved", func() error {
				after := db.HTTP.Metrics()
				grew := func(name string, labels harness.Labels, want float64) error {
					if got := after.Value(name, labels) - before.Value(name, labels); got != want {
						return fmt.Errorf("%s%v grew by %v, want %v", name, labels, got, want)
					}
					return nil
				}
				storageCalls := 0.0
				var storageErr error
				if step.storageOperation != "" {
					storageCalls = 1
					storageErr = grew(storageDuration, storage, 1)
				}
				return errors.Join(
					grew(requests, request, 1), grew(requests, nil, 1),
					grew(requestDuration, operation, 1), grew(requestDuration, nil, 1),
					storageErr, grew(storageDuration, nil, storageCalls),
					grew(inFlight, nil, 0), grew(queued, nil, 0), grew(dropped, nil, 0),
				)
			})
			after := db.HTTP.Metrics()
			if grown := after.Sum(payloadBytes, operation) - before.Sum(payloadBytes, operation); step.payload >= 0 && grown != step.payload {
				t.Errorf("%s%v grew by %v bytes, want %v", payloadBytes, operation, grown, step.payload)
			}
		})
	}
	checkLabels(t, db.HTTP.Metrics())
}

// checkLabels proves that labels are few and never carry what a client sent, and that the histograms have the agreed
// buckets.
func checkLabels(t *testing.T, metrics harness.Metrics) {
	t.Helper()
	allowed := map[string]map[string][]string{
		requests: {"operation": {"write", "read", "collection_write", "collection_read", "get_shard_count", "unknown"},
			"status": {"200", "400", "403", "404", "409", "413", "500", "501", "503"}},
		requestDuration: {"operation": {"write", "read", "collection_write", "collection_read", "get_shard_count", "unknown"}},
		payloadBytes:    {"operation": {"write", "read", "collection_write", "collection_read", "get_shard_count", "unknown"}},
		storageDuration: {"operation": {"read", "write", "write_if_absent"},
			"result": {"ok", "not_found", "already_exists", "too_large", "access_denied", "invalid_name", "unavailable", "error"}},
	}
	for name, labels := range allowed {
		for label := range metrics.LabelNames(name) {
			if labels[label] == nil {
				t.Errorf("%s has the unexpected label %q", name, label)
			}
			for value := range metrics.LabelValues(name, label) {
				if !slices.Contains(labels[label], value) {
					t.Errorf("%s has the unexpected value %s=%q", name, label, value)
				}
			}
		}
	}
	durations := []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}
	sizes := []float64{256, 1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20, 8 << 20}
	for name, want := range map[string][]float64{requestDuration: durations, storageDuration: durations, payloadBytes: sizes} {
		if got := metrics.Buckets(name); !slices.Equal(got, want) {
			t.Errorf("%s has the buckets %v, want %v", name, got, want)
		}
	}
}

// TestDurationsAreSeconds proves that the histograms measure from receipt to reply, in seconds.
func TestDurationsAreSeconds(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	db := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "2s"}).Connect()
	bucket := db.NewBucket()
	lab.Storage.Pause()
	db.Read(bucket, "f").FailsWith(harness.Busy)
	lab.Storage.Unpause()

	harness.Eventually(t, 2*time.Second, "the slow request is measured", func() error {
		metrics := db.HTTP.Metrics()
		request := metrics.Sum(requestDuration, harness.Labels{"operation": "read"})
		storage := metrics.Sum(storageDuration, harness.Labels{"operation": "read", "result": "unavailable"})
		if request < 1.8 || request > 4 || storage < 1.8 || storage > 4 {
			return fmt.Errorf("a request with a 2s deadline was measured as %vs, its storage call as %vs", request, storage)
		}
		return nil
	})
}

// TestHostileHeadersStayOutOfMetrics sends names that would explode or break the metrics if they became labels.
func TestHostileHeadersStayOutOfMetrics(t *testing.T) {
	t.Parallel()
	db := harness.NewLab(t).StartServer(nil).Connect()
	for i := range 50 {
		junk := fmt.Sprintf("junk-%d\"\\{}", i)
		db.Send(&nats.Msg{Subject: db.ShardSubject(0), Header: nats.Header{
			"type": {junk}, "bucketName": {junk}, "fileName": {junk}, "overwrite": {junk},
		}}).FailsWith(harness.BadRequest)
	}
	harness.Eventually(t, 2*time.Second, "all requests are counted as unknown", func() error {
		if got := db.HTTP.Metrics().Value(requests, harness.Labels{"operation": "unknown", "status": "400"}); got != 50 {
			return fmt.Errorf("counted %v, want 50", got)
		}
		return nil
	})
	checkLabels(t, db.HTTP.Metrics())
}
