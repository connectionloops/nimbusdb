package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"NimbusDb/internal/s3fake"
	"NimbusDb/metrics"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// The model test runs random requests against real servers, with the real storage
// client and a fake object store that loses answers, lets writes arrive late and
// repeats them, and with servers that restart. After every request it compares what
// the client was told with what the object store holds. The rules it checks:
//
//   - A line object that was acknowledged is in the line exactly once, at the
//     position the client was told, and no other object is in the line twice.
//   - A line has no gaps.
//   - A line read returns consecutive positions from where it was asked to start, each
//     with the content the object store has there; it reports the end only where the
//     line ends, and it does not stop early without saying why.
//   - A point read returns what the object store holds at that moment.
//   - The object store holds the point object of the last write that was carried out
//     for sure: acknowledged, or stored with its answer lost. Only a write that was
//     held back on its way can replace it when it arrives, and the client of that
//     write was told that its outcome is unknown. Nothing else arrives late, because
//     the server sends every write once.
//
//   - A manifest that names a file that does not exist, as after a restore of files
//     that are older than the manifest, is put right by later writes.
//
// Requests are sent one after the other, except for bursts of line writes to several
// servers at once, so a failure can be reproduced from the seed that is printed.
//
// Set NIMBUS_MODEL_SECONDS to run for that long instead of a fixed number of steps,
// and NIMBUS_MODEL_SEED to repeat a run.

const (
	modelBucket  = "bucket"
	modelKeys    = 5
	modelServers = 2
	modelSteps   = 400
	// modelCacheDelay is the time after its start in which a server of the model fills
	// no point cache. It is long, and the model moves its clock in large steps, so
	// that the seconds a run really takes do not count.
	modelCacheDelay = time.Hour
)

// modelServer is one NimbusDb server of the model with its own subject prefix, so
// that the test can choose which server gets a request.
type modelServer struct {
	prefix string
	server *Server
}

// model is the state of one run.
type model struct {
	t      *testing.T
	random *rand.Rand
	fake   *s3fake.Server
	nats   string
	client *nats.Conn
	// pages collects line read pages; it is a harness for its helper methods only.
	pages   *harness
	servers []*modelServer

	// sequence numbers the objects, so that every object has a body of its own.
	sequence int
	// acknowledged maps the body of every acknowledged line object to its position.
	acknowledged map[string]int64
	// sent holds the body of every line object that was sent, acknowledged or not.
	sent map[string]bool
	// pointValue is the last acknowledged value of the point object of a key, and
	// pointHeld holds the values of its writes that are held back on their way: their
	// clients were told that the outcome is unknown, and any of them may replace the
	// value when it arrives.
	pointValue map[string]string
	pointHeld  map[string][]string
	// ahead is how far the clock of the servers is ahead of the real one, in
	// nanoseconds. Only the model moves it, between two requests.
	ahead atomic.Int64
	// heldAcrossRestart is true while a write may be held back that was sent before
	// the last restart of a server.
	heldAcrossRestart bool
	// restored holds the keys whose manifest was made newer than their files.
	restored map[int]bool
	// counts tells how often each kind of step ran, for the log.
	counts map[string]int
}

// modelConfig returns the configuration of a model server.
func modelConfig(fake *s3fake.Server, natsURL, prefix string) *configurations.Config {
	cfg := testConfig()
	cfg.NATS.URL = natsURL
	cfg.NATS.SubjectPrefix = prefix
	cfg.Blob.Endpoint = fake.Endpoint()
	cfg.Blob.AccessKeyID = "model-key"
	cfg.Blob.SecretAccessKey = "model-secret"
	cfg.Db.LineReaders = 2
	cfg.Db.MaxConcurrentReads = 4
	cfg.Db.PointCacheDelay = modelCacheDelay
	return cfg
}

// start starts the server of a slot, as a new process would: with empty caches.
func (m *model) start(slot *modelServer) {
	m.t.Helper()
	cfg := modelConfig(m.fake, m.nats, slot.prefix)
	store, err := blob.NewClient(context.Background(), cfg)
	if err != nil {
		m.t.Fatalf("NewClient failed: %v", err)
	}
	server, err := NewServer(cfg, connect(m.t, m.nats), store, metrics.New(metrics.BuildInfo{}), allShards(cfg))
	if err != nil {
		m.t.Fatalf("NewServer failed: %v", err)
	}
	server.now = m.now
	if err := server.Start(); err != nil {
		m.t.Fatalf("Start failed: %v", err)
	}
	slot.server = server
}

// now is the clock of the servers of the model.
func (m *model) now() time.Time {
	return time.Now().Add(time.Duration(m.ahead.Load()))
}

// advance moves the clock of the servers forward.
// A server trusts its point cache once modelCacheDelay has passed since its start,
// because it takes every write of the process before it to have arrived by then. The
// model keeps to that: a write from before a restart that is still held back arrives
// before the clock moves. Within the delay it may arrive whenever it likes.
func (m *model) advance(d time.Duration) {
	if m.heldAcrossRestart {
		m.release()
	}
	m.ahead.Add(int64(d))
}

// stop shuts the server of a slot down.
func (m *model) stop(slot *modelServer) {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	if err := slot.server.Shutdown(ctx); err != nil {
		m.t.Fatalf("Shutdown failed: %v", err)
	}
	slot.server.nc.Close()
}

// newModel starts the object store, NATS and the servers.
func newModel(t *testing.T, seed uint64) *model {
	t.Helper()
	m := &model{
		t: t, random: rand.New(rand.NewPCG(seed, 0)), fake: s3fake.New(),
		acknowledged: make(map[string]int64), sent: make(map[string]bool),
		pointValue: make(map[string]string), pointHeld: make(map[string][]string), restored: make(map[int]bool), counts: make(map[string]int),
	}
	t.Cleanup(m.fake.Close)
	m.fake.CreateBucket(modelBucket)
	m.nats = startNATS(t, &natsserver.Options{}).ClientURL()
	m.client = connect(t, m.nats)
	m.pages = &harness{t: t, client: m.client}
	for i := range modelServers {
		slot := &modelServer{prefix: fmt.Sprintf("model%d", i)}
		m.start(slot)
		m.servers = append(m.servers, slot)
	}
	t.Cleanup(func() {
		for _, slot := range m.servers {
			m.stop(slot)
		}
	})
	return m
}

// modelKey returns the name of a key of the model.
func modelKey(index int) string {
	return fmt.Sprintf("tenant/key-%d", index)
}

// request builds a request for a server of the model.
func (m *model) request(slot *modelServer, operationType, key, body string, headers ...string) *nats.Msg {
	msg := nats.NewMsg(slot.prefix + ".shards.0.op")
	msg.Header.Set("type", operationType)
	msg.Header.Set("bucketName", modelBucket)
	msg.Header.Set("partitionKey", key)
	for i := 0; i+1 < len(headers); i += 2 {
		msg.Header.Set(headers[i], headers[i+1])
	}
	msg.Data = []byte(body)
	return msg
}

// do sends a request and returns the status and the body of the reply.
func (m *model) do(msg *nats.Msg) (int, string) {
	m.t.Helper()
	reply, err := m.client.RequestMsg(msg, testWait)
	if err != nil {
		m.t.Fatalf("request to %s failed: %v", msg.Subject, err)
	}
	status, _ := strconv.Atoi(reply.Header.Get(StatusHeader))
	return status, string(reply.Data)
}

// anyServer picks a server at random.
func (m *model) anyServer() *modelServer {
	return m.servers[m.random.IntN(len(m.servers))]
}

// homeServer returns the server that handles the point object of a key. The point
// cache is correct for one server per key, which is all NimbusDb promises today.
func (m *model) homeServer(keyIndex int) *modelServer {
	return m.servers[keyIndex%len(m.servers)]
}

// isLineFile and isPointFile select the requests of the storage client for the files of a key.
func isLineFile(r *http.Request, key string) bool {
	file, ofKey := strings.CutPrefix(r.URL.Path, "/"+modelBucket+"/"+key+"/")
	return ofKey && r.Method == http.MethodPut && len(file) == lineDigits+len(".bin")
}

func isPointFile(r *http.Request, key string) bool {
	return r.Method == http.MethodPut && r.URL.Path == "/"+modelBucket+"/"+pointObject(key)
}

// arm switches a fault on for the writes of one file of a key and returns the function that switches it off.
//
// params:
//   - fault: "lose" (stored, answer lost), "hold" (arrives when released) or "repeat" (carried out twice)
//   - selected: Selects the requests
func (m *model) arm(fault string, selected func(r *http.Request) bool) (disarm func()) {
	switch fault {
	case "lose":
		m.fake.LoseAnswers(selected)
		return func() { m.fake.LoseAnswers(nil) }
	case "hold":
		m.fake.HoldPuts(selected)
		return func() { m.fake.HoldPuts(nil) }
	case "repeat":
		m.fake.RepeatPuts(selected)
		return func() { m.fake.RepeatPuts(nil) }
	default:
		return func() {}
	}
}

// pick returns one of the choices, the first one most of the time.
func (m *model) pick(usual string, rare ...string) string {
	if m.random.IntN(10) > 0 {
		return usual
	}
	return rare[m.random.IntN(len(rare))]
}

// storedPoint returns the point object of a key as the object store has it.
func (m *model) storedPoint(key string) (string, bool) {
	data, exists := m.fake.Object(modelBucket, pointObject(key))
	return string(data), exists
}

// pointWrite writes the point object of a key, sometimes create-only and sometimes with a fault.
func (m *model) pointWrite(keyIndex int) {
	key := modelKey(keyIndex)
	m.sequence++
	value := fmt.Sprintf("point-%d", m.sequence)
	overwrite := m.pick("true", "false")
	fault := m.pick("", "lose", "hold")
	_, existed := m.storedPoint(key)
	disarm := m.arm(fault, func(r *http.Request) bool { return isPointFile(r, key) })
	status, body := m.do(m.request(m.homeServer(keyIndex), "0", key, value, "overwrite", overwrite))
	disarm()

	switch {
	case status == SuccessCode && fault == "":
		// From now on this is the value, until the next write is sent. Only a write
		// whose client was told that its outcome is unknown can still change it.
		m.pointValue[key] = value
	case status == ErrorCodeConflict && overwrite == "false" && existed && fault == "":
		// Refused for sure: nothing has changed
	case status == ErrorCodeUnavailable && fault == "hold":
		m.pointHeld[key] = append(m.pointHeld[key], value)
	case status == ErrorCodeUnavailable && fault == "lose":
		// The object store has carried the write out and only its answer got lost.
		// A create-only write was carried out if there was nothing to keep.
		if overwrite == "true" || !existed {
			m.pointValue[key] = value
		}
	default:
		m.t.Fatalf("point write of %s (overwrite %s, fault %q, existed %t) = %d %s", key, overwrite, fault, existed, status, body)
	}
}

// checkStoredPoint checks the promise for the point object of a key against the object
// store: it holds the object of the last write that was carried out for sure. Nothing
// that arrives late may change that, because nothing is ever sent twice; the writes
// that are held back are the exception, and their clients were told.
func (m *model) checkStoredPoint(key string) {
	m.t.Helper()
	stored, _ := m.storedPoint(key)
	if stored != m.pointValue[key] {
		m.t.Fatalf("the object store has %q for %s, want %q from the last write that was carried out",
			stored, key, m.pointValue[key])
	}
}

// release lets everything arrive that the object store holds back. A held point
// write replaces the value then; which of several held writes of a key comes last
// is up to the object store, but it must be one of them.
func (m *model) release() {
	m.t.Helper()
	m.fake.ReleaseHeld()
	m.heldAcrossRestart = false
	for key, held := range m.pointHeld {
		stored, _ := m.storedPoint(key)
		if stored != m.pointValue[key] && !slices.Contains(held, stored) {
			m.t.Fatalf("after the held writes %v of %s arrived the object store has %q; before it had %q",
				held, key, stored, m.pointValue[key])
		}
		m.pointValue[key] = stored
		delete(m.pointHeld, key)
	}
}

// pointRead reads the point object of a key and compares it with the object store.
func (m *model) pointRead(keyIndex int) {
	key := modelKey(keyIndex)
	status, body := m.do(m.request(m.homeServer(keyIndex), "1", key, ""))
	stored, exists := m.storedPoint(key)
	switch {
	case status == SuccessCode && exists && body == stored:
	case status == ErrorCodeNotFound && !exists:
	default:
		m.t.Fatalf("point read of %s = %d %q, the object store has %q (exists %t)", key, status, body, stored, exists)
	}
	m.checkStoredPoint(key)
}

// lineWrite adds an object to the line of a key through a random server, sometimes with a fault.
func (m *model) lineWrite(keyIndex int) {
	key := modelKey(keyIndex)
	fault := m.pick("", "lose", "hold", "repeat")
	disarm := m.arm(fault, func(r *http.Request) bool { return isLineFile(r, key) })
	status, reply, body := m.sendLineWrite(m.anyServer(), key)
	disarm()

	switch {
	case status == SuccessCode:
		m.acknowledge(key, body, reply)
	case status == ErrorCodeUnavailable && (fault == "lose" || fault == "hold"):
		// Unknown outcome: the object may be in the line now, later or never
	default:
		m.t.Fatalf("line write to %s with fault %q = %d %s", key, fault, status, reply)
	}
}

// sendLineWrite sends one line write with a body of its own and returns the reply and the body.
func (m *model) sendLineWrite(slot *modelServer, key string) (status int, reply, body string) {
	m.sequence++
	body = fmt.Sprintf("%s#%d", key, m.sequence)
	m.sent[body] = true
	status, reply = m.do(m.request(slot, "2", key, body))
	return status, reply, body
}

// acknowledge records a successful line write and checks that its object is where the reply says.
func (m *model) acknowledge(key, body, reply string) {
	var answer LineWriteResponse
	if err := json.Unmarshal([]byte(reply), &answer); err != nil || answer.Position < 1 {
		m.t.Fatalf("reply to a line write = %s", reply)
	}
	if stored, _ := m.fake.Object(modelBucket, lineObject(key, answer.Position)); string(stored) != body {
		m.t.Fatalf("%s was acknowledged at position %d of %s, but the object store has %q there", body, answer.Position, key, stored)
	}
	m.acknowledged[body] = answer.Position
}

// burst sends several line writes for one key to all servers at the same time.
func (m *model) burst(keyIndex int) {
	key := modelKey(keyIndex)
	type result struct {
		status      int
		reply, body string
	}
	count := 2 + m.random.IntN(5)
	results := make(chan result, count)
	for i := range count {
		slot := m.servers[i%len(m.servers)]
		m.sequence++
		body := fmt.Sprintf("%s#%d", key, m.sequence)
		m.sent[body] = true
		msg := m.request(slot, "2", key, body)
		go func() {
			reply, err := m.client.RequestMsg(msg, testWait)
			if err != nil {
				results <- result{body: body, reply: err.Error()}
				return
			}
			status, _ := strconv.Atoi(reply.Header.Get(StatusHeader))
			results <- result{status: status, reply: string(reply.Data), body: body}
		}()
	}
	for range count {
		got := receive(m.t, results, "the reply to a line write of a burst")
		if got.status != SuccessCode {
			m.t.Fatalf("line write of a burst to %s = %d %s", key, got.status, got.reply)
		}
		m.acknowledge(key, got.body, got.reply)
	}
}

// lineRead reads one page of the line of a key through a random server and checks it.
func (m *model) lineRead(keyIndex int) {
	key := modelKey(keyIndex)
	length := m.lineLength(key)
	from := 1 + m.random.Int64N(length+3)
	limit := 1 + m.random.IntN(40)

	msg := m.request(m.anyServer(), "3", key, "", "from", strconv.FormatInt(from, 10), "limit", strconv.Itoa(limit))
	msg.Reply = nats.NewInbox()
	inbox, err := m.client.SubscribeSync(msg.Reply)
	if err != nil {
		m.t.Fatalf("subscribe failed: %v", err)
	}
	defer func() { _ = inbox.Unsubscribe() }()
	if err := m.client.PublishMsg(msg); err != nil {
		m.t.Fatalf("publish failed: %v", err)
	}
	page := m.pages.collectPage(inbox)
	describe := fmt.Sprintf("line read of %s from %d limit %d (line of %d) = %s", key, from, limit, length, page.summary())

	if length == 0 {
		if page.status != ErrorCodeNotFound || len(page.positions) != 0 {
			m.t.Fatalf("%s, want a single 404", describe)
		}
		return
	}
	if page.status != SuccessCode || len(page.positions) > limit {
		m.t.Fatal(describe)
	}
	for i, position := range page.positions {
		stored, _ := m.fake.Object(modelBucket, lineObject(key, position))
		if position != from+int64(i) || page.objects[i] != string(stored) {
			m.t.Fatalf("%s: message %d has position %d and body %q, the object store has %q there", describe, i, position, page.objects[i], stored)
		}
	}
	wantNext := min(from, length+1) + int64(len(page.positions))
	wantEnd := wantNext == length+1
	// A page that stops exactly at its limit on the last object may leave the end open
	endMayBeOpen := wantEnd && len(page.positions) == limit
	if page.final.Next != wantNext || (page.final.End != wantEnd && !endMayBeOpen) {
		m.t.Fatalf("%s, want next=%d end=%t", describe, wantNext, wantEnd)
	}
}

// lineLength returns the number of objects of a line in the object store, and checks
// on the way that the server can find it: the files are counted from 1 upwards.
func (m *model) lineLength(key string) int64 {
	length := int64(0)
	for {
		if _, exists := m.fake.Object(modelBucket, lineObject(key, length+1)); !exists {
			return length
		}
		length++
	}
}

// restore leaves a key as a restore does that brings back files older than the
// manifest: the manifest names a position far behind the end of the line.
func (m *model) restore(keyIndex int) {
	key := modelKey(keyIndex)
	ahead := m.lineLength(key) + 1 + m.random.Int64N(5000)
	m.fake.Put(modelBucket, manifestObject(key), jsonBody(manifest{Format: manifestFormat, Last: ahead}))
	m.restored[keyIndex] = true
}

// checkManifestHeals writes to the line of a restored key until a manifest was due
// twice, and checks that the manifest names the end of the line again. Twice, because
// the server may still hold the etag of the manifest from before the restore: its
// first write is then refused, and the second one looks first.
func (m *model) checkManifestHeals(keyIndex int) {
	key := modelKey(keyIndex)
	slot := m.servers[0]
	due := 0
	for due < 2 {
		status, reply, body := m.sendLineWrite(slot, key)
		if status != SuccessCode {
			m.t.Fatalf("line write to %s = %d %s", key, status, reply)
		}
		m.acknowledge(key, body, reply)
		if m.acknowledged[body]%manifestInterval == 0 {
			due++
		}
	}
	// The manifest is written after the reply; the next request of the key waits for it
	status, reply, body := m.sendLineWrite(slot, key)
	if status != SuccessCode {
		m.t.Fatalf("line write to %s = %d %s", key, status, reply)
	}
	m.acknowledge(key, body, reply)
	want := string(jsonBody(manifest{Format: manifestFormat, Last: m.acknowledged[body] - 1}))
	if stored, _ := m.fake.Object(modelBucket, manifestObject(key)); string(stored) != want {
		m.t.Fatalf("manifest of the restored %s = %s, want %s", key, stored, want)
	}
}

// checkEverything compares all lines in the object store with what was acknowledged.
func (m *model) checkEverything() {
	m.t.Helper()
	bucket, _ := m.fake.Bucket(modelBucket)
	found := make(map[string]int64)
	files := 0
	for keyIndex := range modelKeys {
		key := modelKey(keyIndex)
		length := m.lineLength(key)
		for position := int64(1); position <= length; position++ {
			body := string(bucket.Objects[lineObject(key, position)])
			if earlier, twice := found[body]; twice {
				m.t.Fatalf("%q is in the line of %s twice, at %d and %d", body, key, earlier, position)
			}
			if !m.sent[body] || !strings.HasPrefix(body, key+"#") {
				m.t.Fatalf("position %d of %s holds %q, which nobody wrote to that line", position, key, body)
			}
			found[body] = position
			files++
		}
	}
	for body, position := range m.acknowledged {
		if found[body] != position {
			m.t.Fatalf("%q was acknowledged at position %d, but is at %d (0 = nowhere)", body, position, found[body])
		}
	}
	// Every line file of the bucket was counted, so none lies behind a gap
	for name := range bucket.Objects {
		if strings.HasSuffix(name, ".bin") && !strings.HasSuffix(name, pointFile) {
			files--
		}
	}
	if files != 0 {
		m.t.Fatalf("%d line files of the bucket are not part of a line without gaps", -files)
	}
}

// step runs one random step.
func (m *model) step() {
	keyIndex := m.random.IntN(modelKeys)
	kind := []string{
		"line write", "line write", "line write", "line write", "line read", "line read", "burst",
		"point write", "point write", "point read", "point read", "point read", "release", "restart", "restore", "advance",
	}[m.random.IntN(16)]
	// Restarts are rare: a server that has just started knows nothing, and most
	// trouble needs a server that knows something that is no longer true.
	if (kind == "restart" || kind == "restore") && m.random.IntN(4) > 0 {
		kind = "line write"
	}
	m.counts[kind]++
	switch kind {
	case "line write":
		m.lineWrite(keyIndex)
	case "line read":
		m.lineRead(keyIndex)
	case "burst":
		m.burst(keyIndex)
	case "point write":
		m.pointWrite(keyIndex)
	case "point read":
		m.pointRead(keyIndex)
	case "release":
		m.release()
	case "advance":
		m.advance(time.Duration(m.random.Int64N(int64(modelCacheDelay))))
	case "restore":
		m.restore(keyIndex)
	case "restart":
		// A server forgets with a restart which keys it must not cache. What is held
		// back now may arrive after the restart, as long as the server still waits
		// before it fills its cache: see advance.
		m.heldAcrossRestart = true
		slot := m.anyServer()
		m.stop(slot)
		m.start(slot)
	}
}

func TestModel(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if text := os.Getenv("NIMBUS_MODEL_SEED"); text != "" {
		seed, _ = strconv.ParseUint(text, 10, 64)
	}
	seconds, _ := strconv.Atoi(os.Getenv("NIMBUS_MODEL_SECONDS"))
	t.Logf("seed %d: repeat this run with NIMBUS_MODEL_SEED=%d", seed, seed)

	m := newModel(t, seed)
	started := time.Now()
	steps := 0
	for ; (seconds == 0 && steps < modelSteps) || time.Since(started) < time.Duration(seconds)*time.Second; steps++ {
		m.step()
		if steps%100 == 99 {
			m.checkEverything()
		}
	}
	// What was held back arrives at last, and nothing may break by it
	m.release()
	m.checkEverything()
	for keyIndex := range modelKeys {
		m.pointRead(keyIndex)
		m.lineRead(keyIndex)
	}
	for keyIndex := range modelKeys {
		if m.restored[keyIndex] {
			m.checkManifestHeals(keyIndex)
		}
	}
	m.checkEverything()
	t.Logf("%d steps in %s: %v, %d line objects acknowledged", steps, time.Since(started).Round(time.Millisecond), m.counts, len(m.acknowledged))
}
