package functional

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/nats-io/nats.go"
)

// TestMetricsBeforeTheFirstRequest proves that dashboards and alerts find their series on a fresh server.
func TestMetricsBeforeTheFirstRequest(t *testing.T) {
	t.Parallel()
	metrics := harness.CalmLab(t).StartServer(nil).HTTP.Metrics()

	for _, series := range commonSeries() {
		if !metrics.Has(series.name, series.labels) || metrics.Value(series.name, series.labels) != 0 || metrics.Sum(series.name, series.labels) != 0 {
			t.Errorf("%s%v must exist and be zero", series.name, series.labels)
		}
	}
	for name, want := range map[string]float64{harness.QueuedRequests: 0, harness.InFlightRequests: 0, harness.DroppedMessages: 0, harness.NATSConnected: 1, harness.NATSReconnects: 0} {
		if !metrics.Has(name, nil) || metrics.Value(name, nil) != want {
			t.Errorf("%s must exist and be %v, got %v", name, want, metrics.Value(name, nil))
		}
	}
	if names := metrics.LabelNames(harness.BuildInfo); !names["version"] || !names["commit"] || metrics.Value(harness.BuildInfo, nil) != 1 {
		t.Errorf("%s must be 1 and name version and commit, has labels %v", harness.BuildInfo, slices.Sorted(maps.Keys(names)))
	}
	if metrics.Value(harness.ResidentMemory, nil) <= 0 {
		t.Error("process_resident_memory_bytes is missing or zero")
	}
	// A fresh process may not have used a whole clock tick of CPU time yet, so zero is fine here.
	if !metrics.Has(harness.CPUSeconds, nil) {
		t.Error("process_cpu_seconds_total is missing")
	}
}

// series names one series of a metric.
type series struct {
	// name is that of the metric.
	name string
	// labels select the series.
	labels harness.Labels
}

// commonSeries lists what normal operation produces: every operation with every status that it can have, and every
// storage call with every result that it can have. An alert on a series that does not exist yet would miss its first
// increase. A server may have more series than these.
func commonSeries() []series {
	var all []series
	for operation, statuses := range map[string][]string{
		"read":            {"200", "400", "403", "404", "413", "500", "503"},
		"write":           {"200", "400", "403", "404", "409", "500", "503"},
		"line_write":      {"200", "400", "403", "404", "413", "500", "503"},
		"line_read":       {"200", "400", "403", "404", "413", "500", "503"},
		"get_shard_count": {"200"},
	} {
		for _, status := range statuses {
			all = append(all, series{harness.RequestsTotal, harness.Labels{"operation": operation, "status": status}})
		}
	}
	for _, operation := range []string{"read", "write", "line_read", "line_write", "get_shard_count", "unknown"} {
		all = append(all, series{harness.RequestDuration, harness.Labels{"operation": operation}})
	}
	for operation, results := range map[string][]string{
		"read":            {"ok", "not_found", "too_large", "access_denied", "invalid_name", "unavailable", "error"},
		"write":           {"ok", "not_found", "access_denied", "invalid_name", "unavailable", "error"},
		"write_if_absent": {"ok", "not_found", "already_exists", "access_denied", "invalid_name", "unavailable", "error"},
	} {
		for _, result := range results {
			all = append(all, series{harness.StorageDuration, harness.Labels{"operation": operation, "result": result}})
		}
	}
	for _, cache := range []string{"point", "manifest"} {
		for _, name := range []string{harness.CacheHits, harness.CacheMisses, harness.CacheEvictions, harness.CacheBytes} {
			all = append(all, series{name, harness.Labels{"cache": cache}})
		}
	}
	for _, name := range []string{
		harness.UncacheableKeys, harness.ReplyPermissionErrors, harness.LineReadPages, harness.LineReadObjects,
		harness.LineEndSearches, harness.ManifestWriteFailures,
	} {
		all = append(all, series{name, nil})
	}
	return append(all, series{harness.PayloadBytes, harness.Labels{"operation": "read"}},
		series{harness.PayloadBytes, harness.Labels{"operation": "write"}})
}

// step is one request and what it must do to the metrics.
type step struct {
	// name describes the request.
	name string
	// request is what to send.
	request *nats.Msg
	// operation is the label of the request metrics.
	operation string
	// status is the expected status, in the reply and as a label.
	status int
	// storageOperation and result are the labels of the storage metric. They are empty when the storage must not be asked.
	storageOperation, result string
	// payload is how many bytes of data were written or returned. Only successful reads and writes count at all.
	payload float64
}

// check compares the metrics from before and after the request.
func (s step) check(before, after harness.Metrics) error {
	grew := func(name string, labels harness.Labels, want float64) error {
		if got := after.Value(name, labels) - before.Value(name, labels); got != want {
			return fmt.Errorf("%s%v grew by %v, want %v", name, labels, got, want)
		}
		return nil
	}
	operation := harness.Labels{"operation": s.operation}
	storageCalls, payloads := 0.0, 0.0
	if s.storageOperation != "" {
		storageCalls = 1
	}
	if s.status == harness.OK && (s.operation == "read" || s.operation == "write") {
		payloads = 1
	}
	var payloadErr error
	if grown := after.Sum(harness.PayloadBytes, operation) - before.Sum(harness.PayloadBytes, operation); grown != s.payload {
		payloadErr = fmt.Errorf("%s grew by %v bytes, want %v", harness.PayloadBytes, grown, s.payload)
	}
	// Every bucket counts what is not larger than its bound.
	for _, bound := range sizeBuckets {
		want := 0.0
		if payloads > 0 && s.payload <= bound {
			want = 1
		}
		if grown := after.UpTo(harness.PayloadBytes, operation, bound) - before.UpTo(harness.PayloadBytes, operation, bound); grown != want {
			payloadErr = errors.Join(payloadErr, fmt.Errorf("the bucket up to %v bytes grew by %v, want %v", bound, grown, want))
		}
	}
	// A metric without labels here is the sum of all its series, so nothing else may have grown.
	return errors.Join(
		grew(harness.RequestsTotal, harness.Labels{"operation": s.operation, "status": strconv.Itoa(s.status)}, 1),
		grew(harness.RequestsTotal, nil, 1),
		grew(harness.RequestDuration, operation, 1), grew(harness.RequestDuration, nil, 1),
		grew(harness.StorageDuration, harness.Labels{"operation": s.storageOperation, "result": s.result}, storageCalls),
		grew(harness.StorageDuration, nil, storageCalls),
		grew(harness.PayloadBytes, operation, payloads), grew(harness.PayloadBytes, nil, payloads), payloadErr,
		grew(harness.InFlightRequests, nil, 0), grew(harness.QueuedRequests, nil, 0), grew(harness.DroppedMessages, nil, 0),
	)
}

// TestEveryRequestIsCounted sends one request of each kind and checks exactly which series move.
func TestEveryRequestIsCounted(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(nil).Connect()
	bucket := db.NewBucket()
	db.Storage.Put(bucket, harness.Point("exists"), harness.RandomBytes(300))
	db.Storage.Put(bucket, harness.Point("big"), make([]byte, db.Conn.MaxPayload()+1))
	body := make([]byte, 60)

	steps := []step{
		{name: "write", request: db.WriteRequest(bucket, "new", make([]byte, 700)),
			operation: "write", status: harness.OK, storageOperation: "write", result: "ok", payload: 700},
		{name: "write exactly one bucket", request: db.WriteRequest(bucket, "bucket", make([]byte, 1024)),
			operation: "write", status: harness.OK, storageOperation: "write", result: "ok", payload: 1024},
		{name: "empty write", request: db.WriteRequest(bucket, "empty", nil),
			operation: "write", status: harness.OK, storageOperation: "write", result: "ok"},
		{name: "create", request: db.WriteRequest(bucket, "created", body, harness.CreateOnly()),
			operation: "write", status: harness.OK, storageOperation: "write_if_absent", result: "ok", payload: 60},
		{name: "create existing", request: db.WriteRequest(bucket, "exists", body, harness.CreateOnly()),
			operation: "write", status: harness.Conflict, storageOperation: "write_if_absent", result: "already_exists"},
		{name: "write to a missing bucket", request: db.WriteRequest("nimbus-e2e-missing", "f", body),
			operation: "write", status: harness.NotFound, storageOperation: "write", result: "not_found"},
		{name: "write a name only the storage rejects", request: db.WriteRequest(bucket, strings.Repeat("s", 256), body),
			operation: "write", status: harness.BadRequest, storageOperation: "write", result: "invalid_name"},
		{name: "read", request: db.ReadRequest(bucket, "exists"),
			operation: "read", status: harness.OK, storageOperation: "read", result: "ok", payload: 300},
		{name: "empty read", request: db.ReadRequest(bucket, "empty"),
			operation: "read", status: harness.OK, storageOperation: "read", result: "ok"},
		{name: "read a missing object", request: db.ReadRequest(bucket, "missing"),
			operation: "read", status: harness.NotFound, storageOperation: "read", result: "not_found"},
		{name: "read a large object", request: db.ReadRequest(bucket, "big"),
			operation: "read", status: harness.TooLarge, storageOperation: "read", result: "too_large"},

		{name: "read an invalid name", request: db.ReadRequest(bucket, ".."), operation: "read", status: harness.BadRequest},
		{name: "read without a bucket", request: db.ReadRequest(bucket, "f", harness.Without("bucketName")),
			operation: "read", status: harness.BadRequest},
		{name: "write an invalid name", request: db.WriteRequest(bucket, "a//b", body), operation: "write", status: harness.BadRequest},
		// The storage would refuse this name as well. That it is not asked proves that NimbusDb counts bytes.
		{name: "write a name with too many bytes", request: db.WriteRequest(bucket, longMultiByteName(1001), body),
			operation: "write", status: harness.BadRequest},
		{name: "write to an invalid bucket", request: db.WriteRequest("NO", "f", body), operation: "write", status: harness.BadRequest},
		{name: "write with an invalid overwrite", request: db.WriteRequest(bucket, "f", body, harness.Overwrite("maybe")),
			operation: "write", status: harness.BadRequest},
		{name: "write on the wrong shard", request: db.WriteRequest(bucket, "f", body, harness.OnWrongShard()),
			operation: "write", status: harness.BadRequest},
		{name: "read on the wrong shard", request: db.ReadRequest(bucket, "f", harness.OnWrongShard()),
			operation: "read", status: harness.BadRequest},
		{name: "line write on the wrong shard", request: db.LineWriteRequest(bucket, "f", body, harness.OnWrongShard()),
			operation: "line_write", status: harness.BadRequest},
		{name: "line write that is too large", request: db.LineWriteRequest(bucket, "f", make([]byte, db.LargestLineWrite()+1)),
			operation: "line_write", status: harness.TooLarge},
		{name: "line read with an invalid page", request: db.LineReadRequest(bucket, "f", harness.With("from", "0")),
			operation: "line_read", status: harness.BadRequest},
		{name: "unknown type", request: db.ReadRequest(bucket, "f", harness.With("type", "surprise")),
			operation: "unknown", status: harness.BadRequest},
		{name: "empty type", request: db.ReadRequest(bucket, "f", harness.With("type", "")),
			operation: "unknown", status: harness.BadRequest},
		{name: "no headers", request: &nats.Msg{Subject: db.ShardSubject(0)}, operation: "unknown", status: harness.BadRequest},
		{name: "shard count", request: &nats.Msg{Subject: db.SubjectPrefix + ".config.getShardCount"},
			operation: "get_shard_count", status: harness.OK},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			db := db.For(t)
			before := db.HTTP.Metrics()
			if reply := db.Send(step.request); reply.Status != step.status || reply.Err != nil {
				t.Errorf("status %d, error %v, want %d", reply.Status, reply.Err, step.status)
			}
			db.HTTP.WaitForMetrics("the metrics have moved", func(after harness.Metrics) error { return step.check(before, after) })
		})
	}
	checkFamilies(t, db.HTTP.Metrics())
}

// The upper bounds of the histograms, in seconds and bytes.
var (
	durationBuckets = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}
	sizeBuckets     = []float64{256, 1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20, 8 << 20}
)

// checkFamilies proves that every metric has the agreed type, labels and buckets, and that labels never carry what a
// client sent. The help texts are free.
func checkFamilies(t *testing.T, metrics harness.Metrics) {
	t.Helper()
	for name, want := range map[string]string{
		harness.RequestsTotal: "counter", harness.DroppedMessages: "counter", harness.NATSReconnects: "counter",
		harness.RequestDuration: "histogram", harness.StorageDuration: "histogram", harness.PayloadBytes: "histogram",
		harness.QueuedRequests: "gauge", harness.InFlightRequests: "gauge", harness.NATSConnected: "gauge", harness.BuildInfo: "gauge",
		harness.CPUSeconds: "counter", harness.ResidentMemory: "gauge",
		harness.CacheHits: "counter", harness.CacheMisses: "counter", harness.CacheEvictions: "counter", harness.CacheBytes: "gauge",
		harness.UncacheableKeys: "counter", harness.ReplyPermissionErrors: "counter", harness.LineReadPages: "counter",
		harness.LineReadObjects: "counter", harness.LineEndSearches: "counter", harness.ManifestWriteFailures: "counter",
	} {
		if got := metrics.Type(name); got != want {
			t.Errorf("%s has the type %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{
		harness.QueuedRequests, harness.InFlightRequests, harness.NATSConnected, harness.DroppedMessages, harness.NATSReconnects,
		harness.UncacheableKeys, harness.ReplyPermissionErrors, harness.LineReadPages, harness.LineReadObjects,
		harness.LineEndSearches, harness.ManifestWriteFailures,
	} {
		if labels := metrics.LabelNames(name); len(labels) > 0 {
			t.Errorf("%s has the labels %v, want none", name, labels)
		}
	}
	allowed := map[string]map[string][]string{
		harness.RequestsTotal: {"operation": {"write", "read", "line_write", "line_read", "get_shard_count", "unknown"},
			"status": {"200", "400", "403", "404", "409", "413", "500", "503"}},
		harness.RequestDuration: {"operation": {"write", "read", "line_write", "line_read", "get_shard_count", "unknown"}},
		harness.PayloadBytes:    {"operation": {"write", "read", "line_write", "line_read"}},
		harness.StorageDuration: {"operation": {"read", "write", "write_if_absent", "head", "create", "replace"},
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
	for name, want := range map[string][]float64{
		harness.RequestDuration: durationBuckets, harness.StorageDuration: durationBuckets, harness.PayloadBytes: sizeBuckets,
	} {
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
		request := metrics.Sum(harness.RequestDuration, harness.Labels{"operation": "read"})
		storage := metrics.Sum(harness.StorageDuration, harness.Labels{"operation": "read", "result": "unavailable"})
		if request < 1.8 || request > 8 || storage < 1.8 || storage > 8 {
			return fmt.Errorf("a request with a 2s deadline was measured as %vs, its storage call as %vs", request, storage)
		}
		reads := harness.Labels{"operation": "read"}
		if quick, all := metrics.UpTo(harness.RequestDuration, reads, 1), metrics.UpTo(harness.RequestDuration, reads, 10); quick != 0 || all != 1 {
			return fmt.Errorf("the buckets up to 1s and 10s count %v and %v, want 0 and 1", quick, all)
		}
		return nil
	})
}

// TestRequestDurationIncludesTheQueue lets a request wait for a worker until its deadline. It never reaches the storage,
// so only the time in the queue can make its duration long.
func TestRequestDurationIncludesTheQueue(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(harness.Env{"DB_WORKER_COUNT": "1", "DB_REQUEST_TIMEOUT": "3s"}).Connect()
	bucket := db.NewBucket()
	first := holdOneRequest(t, gate, db, bucket, 0)
	answered := db.Write(bucket, "waits", []byte("x")).FailsWith(harness.Busy).Elapsed.Seconds()
	first.Finish(10 * time.Second).EveryRequestAnsweredOnce(t)

	db.HTTP.WaitForMetrics("the waiting request is measured", func(metrics harness.Metrics) error {
		if waited := metrics.Sum(harness.RequestDuration, harness.Labels{"operation": "write"}); waited < 2 || waited < answered-1 || waited > answered+0.1 {
			return fmt.Errorf("a request that waited in the queue and was answered after %.1fs was measured as %.1fs", answered, waited)
		}
		return nil
	})
}

// TestLineMetrics counts what only lines have: pages, objects, searches for the end, and manifests that were not written.
func TestLineMetrics(t *testing.T) {
	t.Parallel()
	gate, db := gatedServer(t, nil)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, 64)
	db.Storage.PutLine(bucket, "line", 1, line[:63]...)
	gate.Treat("PUT", bucket, harness.Manifest("line"), harness.Always, harness.Answer(http.StatusForbidden, "AccessDenied"))
	db.LineWrite(bucket, "line", line[63]).IsStoredAt(64)
	db.LineRead(bucket, "line").Holds(line...).EndsWith(65, true)
	db.LineRead(bucket, "line", harness.From(10), harness.Limit(5)).Holds(line[9:14]...).EndsWith(15, false)
	db.HTTP.WaitForMetrics("everything about the line is counted", func(metrics harness.Metrics) error {
		var problems []error
		for name, want := range map[string]float64{
			harness.LineReadPages: 2, harness.LineReadObjects: 69, harness.LineEndSearches: 1, harness.ManifestWriteFailures: 1,
			harness.ReplyPermissionErrors: 0, harness.UncacheableKeys: 0,
		} {
			if got := metrics.Value(name, nil); got != want {
				problems = append(problems, fmt.Errorf("%s is %v, want %v", name, got, want))
			}
		}
		return errors.Join(problems...)
	})
	checkFamilies(t, db.HTTP.Metrics())
}

// TestHostileHeadersStayOutOfMetrics sends names that would explode or break the metrics if they became labels.
func TestHostileHeadersStayOutOfMetrics(t *testing.T) {
	t.Parallel()
	db := harness.CalmLab(t).StartServer(nil).Connect()
	for i := range 50 {
		junk := fmt.Sprintf("junk-%d\"\\{}", i)
		db.Send(&nats.Msg{Subject: db.ShardSubject(0), Header: nats.Header{
			"type": {junk}, "bucketName": {junk}, "partitionKey": {junk}, "overwrite": {junk},
		}}).FailsWith(harness.BadRequest)
	}
	db.HTTP.WaitForMetrics("all requests are counted as unknown", func(metrics harness.Metrics) error {
		if got := metrics.Value(harness.RequestsTotal, harness.Labels{"operation": "unknown", "status": "400"}); got != 50 {
			return fmt.Errorf("counted %v, want 50", got)
		}
		return nil
	})
	checkFamilies(t, db.HTTP.Metrics())
}
