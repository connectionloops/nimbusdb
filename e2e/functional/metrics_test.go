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
	metrics := harness.CalmLab(t).StartServer(nil).HTTP.Metrics()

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
	db := harness.CalmLab(t).StartServer(nil).Connect()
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
		// payload is how many bytes of data were written or returned. Only successful reads and writes count at all.
		payload float64
	}
	for _, step := range []step{
		{"write", func(db *harness.DB) { db.Write(bucket, "new", make([]byte, 700)).IsAcknowledged() },
			"write", "200", "write", "ok", 700},
		{"create", func(db *harness.DB) {
			db.Write(bucket, "created", make([]byte, 50), harness.CreateOnly()).IsAcknowledged()
		},
			"write", "200", "write_if_absent", "ok", 50},
		{"create existing", func(db *harness.DB) {
			db.Write(bucket, "exists", make([]byte, 60), harness.CreateOnly()).FailsWith(harness.Conflict)
		}, "write", "409", "write_if_absent", "already_exists", 0},
		{"write to a missing bucket", func(db *harness.DB) {
			db.Write("nimbus-e2e-missing", "f", make([]byte, 60)).FailsWith(harness.NotFound)
		}, "write", "404", "write", "not_found", 0},
		{"read", func(db *harness.DB) { db.Read(bucket, "exists") }, "read", "200", "read", "ok", 300},
		{"read a missing object", func(db *harness.DB) { db.Read(bucket, "missing").FailsWith(harness.NotFound) },
			"read", "404", "read", "not_found", 0},
		{"read a large object", func(db *harness.DB) { db.Read(bucket, "big").FailsWith(harness.TooLarge) },
			"read", "413", "read", "too_large", 0},
		{"name only the storage rejects", func(db *harness.DB) {
			db.Write(bucket, strings.Repeat("s", 256), make([]byte, 60)).FailsWith(harness.BadRequest)
		}, "write", "400", "write", "invalid_name", 0},
		{"empty write", func(db *harness.DB) { db.Write(bucket, "empty", nil).IsAcknowledged() }, "write", "200", "write", "ok", 0},
		{"empty read", func(db *harness.DB) { db.Read(bucket, "empty").Returns(nil) }, "read", "200", "read", "ok", 0},
		// The storage would refuse this name as well. That it is not asked proves that NimbusDb counts bytes.
		{"name with too many bytes", func(db *harness.DB) {
			db.Write(bucket, longMultiByteName(1025), make([]byte, 60)).FailsWith(harness.BadRequest)
		}, "write", "400", "", "", 0},
		{"invalid read", func(db *harness.DB) { db.Read(bucket, "..").FailsWith(harness.BadRequest) },
			"read", "400", "", "", 0},
		{"invalid write", func(db *harness.DB) { db.Write(bucket, "a//b", make([]byte, 60)).FailsWith(harness.BadRequest) },
			"write", "400", "", "", 0},
		{"collection write", func(db *harness.DB) {
			db.Write(bucket, "c", nil, harness.With("type", harness.TypeCollectionWrite)).FailsWith(harness.NotImplemented)
		}, "collection_write", "501", "", "", 0},
		{"collection read", func(db *harness.DB) {
			db.Read(bucket, "c", harness.With("type", harness.TypeCollectionRead)).FailsWith(harness.NotImplemented)
		}, "collection_read", "501", "", "", 0},
		{"unknown type", func(db *harness.DB) {
			db.Read(bucket, "f", harness.With("type", "surprise")).FailsWith(harness.BadRequest)
		}, "unknown", "400", "", "", 0},
		{"shard count", func(db *harness.DB) { db.ShardCount() }, "get_shard_count", "200", "", "", 0},
	} {
		t.Run(step.name, func(t *testing.T) {
			db := db.For(t)
			before := db.HTTP.Metrics()
			step.send(db)
			request := harness.Labels{"operation": step.operation, "status": step.status}
			operation := harness.Labels{"operation": step.operation}
			storage := harness.Labels{"operation": step.storageOperation, "result": step.result}
			payloads := 0.0
			if step.status == "200" && (step.operation == "read" || step.operation == "write") {
				payloads = 1
			}
			after := db.HTTP.WaitForMetrics("the metrics have moved", func(after harness.Metrics) error {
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
					grew(payloadBytes, operation, payloads), grew(payloadBytes, nil, payloads),
					grew(inFlight, nil, 0), grew(queued, nil, 0), grew(dropped, nil, 0),
				)
			})
			if grown := after.Sum(payloadBytes, nil) - before.Sum(payloadBytes, nil); grown != step.payload {
				t.Errorf("%s grew by %v bytes, want %v", payloadBytes, grown, step.payload)
			}
		})
	}
	checkFamilies(t, db.HTTP.Metrics())
}

// checkFamilies proves that every metric has the agreed type, labels and buckets, and that labels never carry what a
// client sent. The help texts are free.
func checkFamilies(t *testing.T, metrics harness.Metrics) {
	t.Helper()
	for name, want := range map[string]string{
		requests: "counter", dropped: "counter", reconnects: "counter",
		requestDuration: "histogram", storageDuration: "histogram", payloadBytes: "histogram",
		queued: "gauge", inFlight: "gauge", connected: "gauge", buildInfo: "gauge",
		"process_cpu_seconds_total": "counter", "process_resident_memory_bytes": "gauge",
	} {
		if got := metrics.Type(name); got != want {
			t.Errorf("%s has the type %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{queued, inFlight, connected, dropped, reconnects} {
		if labels := metrics.LabelNames(name); len(labels) > 0 {
			t.Errorf("%s has the labels %v, want none", name, labels)
		}
	}
	allowed := map[string]map[string][]string{
		requests: {"operation": {"write", "read", "collection_write", "collection_read", "get_shard_count", "unknown"},
			"status": {"200", "400", "403", "404", "409", "413", "500", "501", "503"}},
		requestDuration: {"operation": {"write", "read", "collection_write", "collection_read", "get_shard_count", "unknown"}},
		payloadBytes:    {"operation": {"write", "read"}},
		storageDuration: {"operation": {"read", "write", "write_if_absent"},
			"result": {"ok", "not_found", "already_exists", "too_large", "access_denied", "invalid_name", "unavailable", "error"}},
	}
	for name, labels := range allowed {
		if got, want := slices.Sorted(maps.Keys(metrics.LabelNames(name))), slices.Sorted(maps.Keys(labels)); !slices.Equal(got, want) {
			t.Errorf("%s has the labels %v, want %v", name, got, want)
		}
		for label := range metrics.LabelNames(name) {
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
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "2s"}).Connect()
	bucket := db.NewBucket()
	gate.Close()
	db.Read(bucket, "f").FailsWith(harness.Busy)

	db.HTTP.WaitForMetrics("the slow request is measured", func(metrics harness.Metrics) error {
		request := metrics.Sum(requestDuration, harness.Labels{"operation": "read"})
		storage := metrics.Sum(storageDuration, harness.Labels{"operation": "read", "result": "unavailable"})
		if request < 1.8 || request > 4 || storage < 1.8 || storage > 4 {
			return fmt.Errorf("a request with a 2s deadline was measured as %vs, its storage call as %vs", request, storage)
		}
		return nil
	})
}

// TestRequestDurationIncludesTheQueue sends two requests to one worker whose storage hangs. The second one waits until
// its deadline and never reaches the storage, so only the time in the queue can make its duration long.
func TestRequestDurationIncludesTheQueue(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_WORKER_COUNT": "1", "DB_REQUEST_TIMEOUT": "3s"}).Connect()
	bucket := db.NewBucket()
	first := holdOneRequest(t, gate, db, bucket)
	db.Write(bucket, "waits", []byte("x")).FailsWith(harness.Busy)
	first.Finish(5 * time.Second).EveryRequestAnsweredOnce(t)

	db.HTTP.WaitForMetrics("the waiting request is measured", func(metrics harness.Metrics) error {
		if waited := metrics.Sum(requestDuration, harness.Labels{"operation": "write"}); waited < 2.5 || waited > 4.5 {
			return fmt.Errorf("a request that waited 3s in the queue was measured as %vs", waited)
		}
		return nil
	})
}

// TestHostileHeadersStayOutOfMetrics sends names that would explode or break the metrics if they became labels.
func TestHostileHeadersStayOutOfMetrics(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(nil).Connect()
	for i := range 50 {
		junk := fmt.Sprintf("junk-%d\"\\{}", i)
		db.Send(&nats.Msg{Subject: db.ShardSubject(0), Header: nats.Header{
			"type": {junk}, "bucketName": {junk}, "fileName": {junk}, "overwrite": {junk},
		}}).FailsWith(harness.BadRequest)
	}
	db.HTTP.WaitForMetrics("all requests are counted as unknown", func(metrics harness.Metrics) error {
		if got := metrics.Value(requests, harness.Labels{"operation": "unknown", "status": "400"}); got != 50 {
			return fmt.Errorf("counted %v, want 50", got)
		}
		return nil
	})
	checkFamilies(t, db.HTTP.Metrics())
}
