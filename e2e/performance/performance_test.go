// Package performance measures throughput and latency of NimbusDb and, with the same load, of the storage alone. The
// difference is what NimbusDb and NATS add.
package performance

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/nats-io/nats.go"
)

// openLoop is the name of the scenario with a fixed rate. Its throughput is the rate, whoever answers.
const openLoop = "mixed, open loop"

// requestLimit bounds every single request.
const requestLimit = 15 * time.Second

// TestMain refuses to start without a stack and a server image.
func TestMain(m *testing.M) {
	harness.RunSuite(m, harness.SharedStackIsUp, harness.ServerImageExists)
}

// settings is the shape of the load. Every field has an environment variable, see e2e/README.md.
type settings struct {
	// Duration is the length of each run.
	Duration time.Duration `json:"durationNs"`
	// Clients is the number of concurrent clients in closed-loop runs.
	Clients int `json:"clients"`
	// Connections is the number of NATS connections the clients share.
	Connections int `json:"connections"`
	// Rate is the number of requests per second in open-loop runs.
	Rate float64 `json:"ratePerSecond"`
	// ObjectSize is the size of every object in bytes.
	ObjectSize int `json:"objectSizeBytes"`
	// ReadShare is the share of reads in mixed runs, from 0 to 1.
	ReadShare float64 `json:"readShare"`
	// Objects is the number of different objects.
	Objects int `json:"objects"`
}

// readSettings takes the settings from the environment.
func readSettings(t *testing.T) settings {
	t.Helper()
	return settings{
		Duration:    harness.Duration(t, "E2E_PERF_DURATION", 10*time.Second),
		Clients:     int(harness.Number(t, "E2E_PERF_CLIENTS", 32)),
		Connections: int(harness.Number(t, "E2E_PERF_CONNECTIONS", 4)),
		Rate:        harness.Number(t, "E2E_PERF_RATE", 500),
		ObjectSize:  int(harness.Number(t, "E2E_PERF_OBJECT_SIZE", 4096)),
		ReadShare:   harness.Number(t, "E2E_PERF_READ_SHARE", 0.8),
		Objects:     int(harness.Number(t, "E2E_PERF_OBJECTS", 1000)),
	}
}

// store is something that can be measured: NimbusDb or the storage itself.
type store interface {
	// read fetches an object and checks its length.
	read(key string, size int) error
	// write stores an object.
	write(key string, body []byte) error
}

// viaNimbus reaches the objects through NimbusDb.
type viaNimbus struct {
	// db builds the requests.
	db *harness.DB
	// bucket holds the objects.
	bucket string
	// connections share the load.
	connections []*nats.Conn
}

// newViaNimbus opens the connections that share the load.
func newViaNimbus(t *testing.T, db *harness.DB, bucket string, s settings) viaNimbus {
	t.Helper()
	nimbus := viaNimbus{db: db, bucket: bucket}
	for range s.Connections {
		nimbus.connections = append(nimbus.connections, harness.Dial(t, db.Endpoints))
	}
	return nimbus
}

// readPage reads the first page of a line and checks how many objects it has. The request counts as answered when the last
// message is here.
func (v viaNimbus) readPage(line string, objects int) error {
	conn := v.connections[rand.IntN(len(v.connections))]
	request := v.db.LineReadRequest(v.bucket, line)
	request.Reply = nats.NewInbox()
	messages, err := conn.SubscribeSync(request.Reply)
	if err != nil {
		return err
	}
	defer func() { _ = messages.Unsubscribe() }()
	if err := messages.SetPendingLimits(-1, -1); err != nil {
		return err
	}
	if err := conn.PublishMsg(request); err != nil {
		return err
	}
	rules := harness.NewPageRules(request)
	for count := 0; ; count++ {
		msg, err := messages.NextMsg(requestLimit)
		if err != nil {
			return err
		}
		message, last, err := rules.Check(msg)
		switch {
		case err != nil:
			return err
		case !last:
			continue
		case message.Status != harness.OK:
			return fmt.Errorf("status %d", message.Status)
		case count != objects:
			return fmt.Errorf("a page of the wrong length")
		}
		return nil
	}
}

// send performs one request on one of the connections.
func (v viaNimbus) send(msg *nats.Msg) ([]byte, error) {
	reply, err := v.connections[rand.IntN(len(v.connections))].RequestMsg(msg, requestLimit)
	if err != nil {
		return nil, err
	}
	status, err := harness.ParseReply(reply)
	if err != nil {
		return nil, err
	}
	if status != harness.OK {
		return nil, fmt.Errorf("status %d", status)
	}
	return reply.Data, nil
}

// read fetches an object through NimbusDb.
func (v viaNimbus) read(key string, size int) error {
	body, err := v.send(v.db.ReadRequest(v.bucket, key))
	if err == nil && len(body) != size {
		err = fmt.Errorf("got a body of the wrong length")
	}
	return err
}

// write stores an object through NimbusDb.
func (v viaNimbus) write(key string, body []byte) error {
	_, err := v.send(v.db.WriteRequest(v.bucket, key, body))
	return err
}

// direct reaches the objects in the storage without NimbusDb.
type direct struct {
	// client keeps one connection per load client open.
	client *minio.Core
	// bucket holds the objects.
	bucket string
}

// newDirect builds a storage client that is as good as the one a careful application would use.
func newDirect(t *testing.T, endpoints harness.Endpoints, bucket string, clients int) direct {
	t.Helper()
	transport, err := minio.DefaultTransport(false)
	if err != nil {
		t.Fatalf("create transport: %v", err)
	}
	transport.MaxIdleConnsPerHost = clients
	client, err := minio.NewCore(endpoints.S3Endpoint, &minio.Options{
		Creds:     credentials.NewStaticV4(endpoints.S3AccessKey, endpoints.S3SecretKey, ""),
		Transport: http.RoundTripper(transport),
	})
	if err != nil {
		t.Fatalf("create storage client: %v", err)
	}
	return direct{client: client, bucket: bucket}
}

// read fetches an object from the storage.
func (d direct) read(key string, size int) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestLimit)
	defer cancel()
	object, _, _, err := d.client.GetObject(ctx, d.bucket, harness.Point(key), minio.GetObjectOptions{})
	if err != nil {
		return err
	}
	defer func() { _ = object.Close() }()
	body, err := io.ReadAll(object)
	if err == nil && len(body) != size {
		err = fmt.Errorf("got a body of the wrong length")
	}
	return err
}

// write stores an object in the storage.
func (d direct) write(key string, body []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), requestLimit)
	defer cancel()
	_, err := d.client.PutObject(ctx, d.bucket, harness.Point(key), bytes.NewReader(body), int64(len(body)), "", "", minio.PutObjectOptions{})
	return err
}

// TestPerformance runs every scenario against the storage and against NimbusDb and writes the report. It fails only when
// a threshold that somebody set is missed, or when more than E2E_PERF_MAX_ERROR_PERCENT of the requests fail.
func TestPerformance(t *testing.T) {
	started := time.Now()
	s := readSettings(t)
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	body := harness.RandomBytes(s.ObjectSize)

	nimbus := newViaNimbus(t, db, bucket, s)
	storage := newDirect(t, db.Endpoints, bucket, s.Clients)
	prepare(t, storage, s, body)

	randomKey := func() string { return fmt.Sprintf("object-%d", rand.IntN(s.Objects)) }
	reads := func(target store) load.Work {
		return func(int) error { return target.read(randomKey(), s.ObjectSize) }
	}
	writes := func(target store) load.Work {
		return func(int) error { return target.write(randomKey(), body) }
	}
	mixed := func(target store) load.Work {
		return func(int) error {
			if rand.Float64() < s.ReadShare {
				return target.read(randomKey(), s.ObjectSize)
			}
			return target.write(randomKey(), body)
		}
	}
	closed := func(work load.Work) load.Measurement { return load.Closed(work, s.Clients, s.Duration) }
	open := func(work load.Work) load.Measurement { return load.Open(work, s.Rate, s.Duration) }

	// The first reads of each object fill the cache, which has room for all of them.
	warmUp(t, s, mixed(storage), mixed(nimbus), reads(nimbus))
	var results []result
	for i, scenario := range []struct {
		// name appears in the report.
		name string
		// work chooses the requests for a target.
		work func(store) load.Work
		// run generates the load.
		run func(load.Work) load.Measurement
	}{
		{"read, hot cache", reads, closed},
		{"write, closed loop", writes, closed},
		{"mixed, closed loop", mixed, closed},
		{openLoop, mixed, open},
	} {
		measure := func(target string, through store) {
			results = append(results, newResult(scenario.name, target, scenario.run(scenario.work(through))))
		}
		// Whoever runs second finds a storage that has just worked. So they take turns.
		if i%2 == 0 {
			measure("storage", storage)
			measure("nimbusdb", nimbus)
		} else {
			measure("nimbusdb", nimbus)
			measure("storage", storage)
		}
	}
	results = append(results, withoutCache(t, s, body, reads, closed)...)
	results = append(results, lines(t, nimbus, s, body, closed)...)
	// The shard count needs no storage, so this is the cost of NATS and of NimbusDb's messaging alone.
	results = append(results, newResult("shard count, closed loop", "nimbusdb", closed(func(int) error {
		_, err := nimbus.send(&nats.Msg{Subject: db.SubjectPrefix + ".config.getShardCount"})
		return err
	})))

	publish(t, started, s, results)
	checkThresholds(t, results)
}

// withoutCache measures reads that all go to the storage. They need a server of their own without a point cache, and that has
// a storage of its own, which is the baseline here.
func withoutCache(t *testing.T, s settings, body []byte, reads func(store) load.Work, closed func(load.Work) load.Measurement) []result {
	t.Helper()
	const scenario = "read, no cache"
	db := harness.CalmLab(t).StartServer(harness.Env{"DB_POINT_CACHE_MB": "0"}).Connect()
	bucket := db.NewBucket()
	nimbus, storage := newViaNimbus(t, db, bucket, s), newDirect(t, db.Endpoints, bucket, s.Clients)
	prepare(t, storage, s, body)
	warmUp(t, s, reads(storage), reads(nimbus))
	return []result{
		newResult(scenario, "storage", closed(reads(storage))),
		newResult(scenario, "nimbusdb", closed(reads(nimbus))),
	}
}

// lines measures line writes to a single line, which one worker has to do one after the other, and to many lines, and line
// reads of the longest page of small objects and of a page of large ones.
func lines(t *testing.T, nimbus viaNimbus, s settings, body []byte, closed func(load.Work) load.Measurement) []result {
	t.Helper()
	db := nimbus.db
	large := harness.RandomBytes(db.LargestLineWrite())
	small := slices.Repeat([][]byte{body}, harness.MaxPageObjects)
	db.Storage.PutLine(nimbus.bucket, "small-objects", 1, small...)
	db.Storage.PutLine(nimbus.bucket, "large-objects", 1, slices.Repeat([][]byte{large}, 8)...)
	write := func(line func() string) load.Work {
		return func(int) error {
			_, err := nimbus.send(db.LineWriteRequest(nimbus.bucket, line(), body))
			return err
		}
	}
	read := func(line string, objects int) load.Work {
		return func(int) error { return nimbus.readPage(line, objects) }
	}
	// More readers than this would be refused.
	fewClients := func(work load.Work) load.Measurement { return load.Closed(work, min(s.Clients, 8), s.Duration) }
	many := func() string { return fmt.Sprintf("line-%d", rand.IntN(s.Objects)) }
	return []result{
		newResult("line write, one line", "nimbusdb", load.Closed(write(func() string { return "one" }), min(s.Clients, 16), s.Duration)),
		newResult("line write, many lines", "nimbusdb", closed(write(many))),
		newResult(fmt.Sprintf("line read, %d small", len(small)), "nimbusdb", fewClients(read("small-objects", len(small)))),
		newResult("line read, 8 large", "nimbusdb", fewClients(read("large-objects", 8))),
	}
}

// warmUp lets both targets open their connections before anything is measured. The server has its own to the storage,
// which only requests through it can open.
func warmUp(t *testing.T, s settings, works ...load.Work) {
	t.Helper()
	for _, work := range works {
		if warm := load.Closed(work, s.Clients, min(2*time.Second, s.Duration)); len(warm.Succeeded) == 0 {
			t.Fatalf("no request succeeded during the warm-up: %v", warm.Errors)
		}
	}
}

// prepare stores every object once.
func prepare(t *testing.T, storage direct, s settings, body []byte) {
	t.Helper()
	keys := make(chan int)
	var writers sync.WaitGroup
	for range s.Clients {
		writers.Go(func() {
			for key := range keys {
				if err := storage.write(fmt.Sprintf("object-%d", key), body); err != nil {
					t.Errorf("prepare object %d: %v", key, err)
				}
			}
		})
	}
	for key := range s.Objects {
		keys <- key
	}
	close(keys)
	writers.Wait()
	if t.Failed() {
		t.FailNow()
	}
}

// checkThresholds compares the results with the limits from the environment. Throughput and latency limits concern
// NimbusDb only and are off by default, because they say more about the machine than about the code. Failures count for
// the storage too: a baseline that failed is no baseline.
func checkThresholds(t *testing.T, results []result) {
	t.Helper()
	minThroughput := harness.Number(t, "E2E_PERF_MIN_THROUGHPUT", 0)
	maxP99 := harness.Duration(t, "E2E_PERF_MAX_P99", 0)
	maxErrors := harness.Number(t, "E2E_PERF_MAX_ERROR_PERCENT", 1)
	for _, r := range results {
		if r.Succeeded == 0 {
			t.Errorf("%s on %s: no request succeeded", r.Scenario, r.Target)
			continue
		}
		if failed := 100 * float64(r.Failed) / float64(r.Failed+r.Succeeded); failed > maxErrors {
			t.Errorf("%s on %s: %.2f%% of the requests failed, want at most %.2f%%", r.Scenario, r.Target, failed, maxErrors)
		}
		if r.Target != "nimbusdb" {
			continue
		}
		if r.Scenario != openLoop && r.Throughput < minThroughput {
			t.Errorf("%s: %.0f requests/s, want at least %.0f", r.Scenario, r.Throughput, minThroughput)
		}
		if limit := float64(maxP99.Microseconds()) / 1000; maxP99 > 0 && r.P99 > limit {
			t.Errorf("%s: p99 is %.2f ms (%d failed requests not included), want at most %.2f ms", r.Scenario, r.P99, r.Failed, limit)
		}
	}
}
