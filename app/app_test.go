package app

import (
	"NimbusDb/configurations"
	"NimbusDb/internal/s3fake"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func TestApp_ServesRequestsHealthAndMetrics(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})

	if status, body := env.write("dir/file", "hello"); status != "200" || body != okBody {
		t.Fatalf("write = %s %q", status, body)
	}
	if status, body := env.read("/dir/file"); status != "200" || body != "hello" {
		t.Fatalf("read = %s %q", status, body)
	}
	if bucket, _ := env.s3.Bucket("bucket"); string(bucket.Objects["dir/file/0.bin"]) != "hello" {
		t.Errorf("object store has %q, want the written data", bucket.Objects["dir/file/0.bin"])
	}
	reply, err := env.client.Request("nimbus.config.getShardCount", nil, testWait)
	if err != nil || string(reply.Data) != `{"shardCount":1}` {
		t.Fatalf("getShardCount = %v, error %v", reply, err)
	}

	address := env.app.HTTPAddr()
	if status, body := httpGet(t, address, "/health"); status != 200 {
		t.Errorf("/health = %d %q", status, body)
	}
	if status, body := httpGet(t, address, "/ready"); status != 200 {
		t.Errorf("/ready = %d %q", status, body)
	}
	_, scraped := httpGet(t, address, "/metrics")
	for _, line := range []string{
		`nimbusdb_nats_connected 1`,
		`nimbusdb_requests_total{operation="write",status="200"} 1`,
		`nimbusdb_requests_total{operation="read",status="200"} 1`,
		`nimbusdb_storage_operation_duration_seconds_count{operation="write",result="ok"} 1`,
		`nimbusdb_dropped_messages_total 0`,
		`nimbusdb_build_info{commit="unknown",goversion="` + strings.TrimSpace(goVersion()) + `",version="dev"} 1`,
	} {
		if !strings.Contains(scraped, line+"\n") {
			t.Errorf("/metrics has no line %q", line)
		}
	}

	if err := env.app.Shutdown(); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if env.app.Ready() {
		t.Error("the app is ready after Shutdown")
	}
	if !env.app.nc.IsClosed() {
		t.Error("the NATS connection is open after Shutdown")
	}
	if status, _ := httpGet(t, address, "/health"); status != 0 {
		t.Errorf("the HTTP server still answers after Shutdown (%d)", status)
	}
}

// The connection must be named, so operators can find NimbusDb in the NATS connection list.
func TestApp_NATSConnectionIsNamed(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	if name := env.app.nc.Opts.Name; name != "nimbusdb" {
		t.Errorf("connection name = %q, want nimbusdb", name)
	}
}

// Shutdown must answer what was received and get the replies to NATS before it
// closes the connection. It is not ready while it does so, but still alive.
func TestShutdown_AnswersEverythingAndFlushesReplies(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	if status, _ := env.write("warm-up", "x"); status != "200" {
		t.Fatalf("warm-up write = %s", status)
	}
	entered, release := blockS3(t, env.s3)

	const count = 100
	var replies []func() (string, string)
	for i := 0; i < count; i++ {
		replies = append(replies, env.send(shardRequest("0", fmt.Sprintf("file-%d", i), "data")))
	}
	receive(t, entered, "a request to reach the object store")
	// The invalid request is a marker: the callback answers it itself, so its reply
	// shows that the callbacks have taken every message sent before it.
	if status, _ := env.request(shardRequest("0", "a/../b", "")); status != "400" {
		t.Fatalf("invalid request = %s, want 400", status)
	}

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- env.app.Shutdown() }()
	eventually(t, "the app to become not ready", func() bool { return !env.app.Ready() })
	if status, _ := httpGet(t, env.app.HTTPAddr(), "/ready"); status != 503 {
		t.Errorf("/ready during shutdown = %d, want 503", status)
	}
	if status, _ := httpGet(t, env.app.HTTPAddr(), "/health"); status != 200 {
		t.Errorf("/health during shutdown = %d, want 200", status)
	}

	release()
	if err := receive(t, shutdownDone, "Shutdown"); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	// The app is gone now. Every reply must already be at the NATS server.
	for i, await := range replies {
		if status, body := await(); status != "200" || body != okBody {
			t.Fatalf("reply %d = %s %q, want 200", i, status, body)
		}
	}
	if bucket, _ := env.s3.Bucket("bucket"); len(bucket.Objects) != count+1 {
		t.Errorf("object store has %d objects, want %d", len(bucket.Objects), count+1)
	}
}

func TestShutdown_GivesUpAtTheShutdownTimeout(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, func(cfg *configurations.Config) {
		cfg.ShutdownTimeout = 100 * time.Millisecond
	}, Options{})
	entered, _ := blockS3(t, env.s3)
	env.send(shardRequest("0", "stuck", "data"))
	receive(t, entered, "the request to reach the object store")

	code := env.app.serve(canceledContext())
	if code != exitFailure {
		t.Errorf("exit code = %d, want %d after an unclean shutdown", code, exitFailure)
	}
	if !env.app.nc.IsClosed() {
		t.Error("the NATS connection is still open after the shutdown limit")
	}
}

// canceledContext returns a context that asks for shutdown right away.
func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestServe_StopsCleanlyWhenAskedTo(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- env.app.serve(ctx) }()

	if status, _ := env.write("file", "x"); status != "200" {
		t.Fatalf("write = %s", status)
	}
	cancel()
	if code := receive(t, done, "serve to return"); code != exitOK {
		t.Errorf("exit code = %d, want %d", code, exitOK)
	}
}

// If nats.go ever closes the connection for good, the process must end with an error,
// so that its supervisor restarts it. Staying up would mean an instance that looks
// alive and never gets a request again.
func TestServe_EndsWithFailureWhenNATSConnectionCloses(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	done := make(chan int, 1)
	go func() { done <- env.app.serve(context.Background()) }()

	env.app.nc.Close()

	if code := receive(t, done, "serve to return"); code != exitFailure {
		t.Errorf("exit code = %d, want %d", code, exitFailure)
	}
	if status, _ := httpGet(t, env.app.HTTPAddr(), "/health"); status != 0 {
		t.Errorf("the HTTP server still answers (%d)", status)
	}
}

// A NATS outage longer than the default reconnect budget of nats.go (60 attempts)
// must not end the connection: the app reconnects whenever NATS is back.
func TestApp_ReconnectsAfterLongNATSOutage(t *testing.T) {
	var attempts atomic.Int32
	env := startApp(t, &natsserver.Options{}, nil, Options{NATSOptions: []nats.Option{
		nats.CustomReconnectDelay(func(int) time.Duration {
			attempts.Add(1)
			return time.Millisecond
		}),
	}})
	if status, _ := env.write("before", "x"); status != "200" {
		t.Fatalf("write before the outage = %s", status)
	}
	port := env.nats.Addr().(*net.TCPAddr).Port

	env.nats.Shutdown()
	env.nats.WaitForShutdown()
	eventually(t, "the app to notice the outage", func() bool { return !env.app.Ready() })
	if status, _ := httpGet(t, env.app.HTTPAddr(), "/ready"); status != 503 {
		t.Errorf("/ready during the outage = %d, want 503", status)
	}
	if _, scraped := httpGet(t, env.app.HTTPAddr(), "/metrics"); !strings.Contains(scraped, "nimbusdb_nats_connected 0\n") {
		t.Error("nimbusdb_nats_connected is not 0 during the outage")
	}
	eventually(t, "more reconnect attempts than nats.go makes by default", func() bool { return attempts.Load() > 200 })
	if env.app.nc.IsClosed() {
		t.Fatal("the NATS connection was closed during the outage")
	}

	startNATS(t, port, &natsserver.Options{})
	eventually(t, "the app to reconnect", env.app.Ready)

	// The subscriptions are back as well.
	client := connect(t, env.nats.ClientURL())
	reply, err := client.RequestMsg(shardRequest("1", "before", ""), testWait)
	if err != nil || reply.Header.Get("nimbusStatus") != "200" || string(reply.Data) != "x" {
		t.Fatalf("read after the outage: reply %v, error %v", reply, err)
	}
	_, scraped := httpGet(t, env.app.HTTPAddr(), "/metrics")
	for _, line := range []string{"nimbusdb_nats_connected 1", "nimbusdb_nats_reconnects_total 1"} {
		if !strings.Contains(scraped, line+"\n") {
			t.Errorf("/metrics has no line %q after the outage", line)
		}
	}
	if err := env.app.Shutdown(); err != nil {
		t.Errorf("Shutdown after the reconnect failed: %v", err)
	}
}

// An object store outage shows in replies and metrics, but must not make the instance
// not ready: all instances share the store and would leave the load balancer together.
func TestApp_StorageOutageGives503AndStaysReady(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	env.s3.Close()

	status, body := env.write("file", "data")
	if status != "503" || !strings.HasSuffix(body, `,"status":503}`) {
		t.Fatalf("write during the storage outage = %s %q, want 503", status, body)
	}
	for _, internal := range []string{env.s3.Endpoint(), "127.0.0.1", "dial", "refused", "http"} {
		if strings.Contains(body, internal) {
			t.Errorf("reply %q leaks %q", body, internal)
		}
	}
	if !env.app.Ready() {
		t.Error("the app is not ready during a storage outage")
	}
}

func TestApp_MissingObjectGives404(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	if status, _ := env.read("missing"); status != "404" {
		t.Errorf("read of a missing object = %s, want 404", status)
	}
}

// A bucket that is gone is the server's problem. Nobody may be told that an object does
// not exist or that a line is empty, and the reply does not name the bucket.
func TestApp_MissingBucketGives500(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, func(cfg *configurations.Config) { cfg.Blob.Bucket = "the-bucket" }, Options{})
	if status, _ := env.request(shardRequest("2", "known", "first")); status != "200" {
		t.Fatalf("line write = %s, want 200", status)
	}
	env.s3.DeleteBucket("the-bucket")

	createOnly := shardRequest("0", "file", "data")
	createOnly.Header.Set("overwrite", "false")
	farPage := shardRequest("3", "known", "")
	farPage.Header.Set("from", "9")
	for name, msg := range map[string]*nats.Msg{
		"point read":                    shardRequest("1", "file", ""),
		"point write":                   shardRequest("0", "file", "data"),
		"create-only write":             createOnly,
		"write to an unknown line":      shardRequest("2", "unknown", "data"),
		"read of an unknown line":       shardRequest("3", "unknown", ""),
		"read of a known line":          shardRequest("3", "known", ""),
		"read behind the end of a line": farPage,
	} {
		status, body := env.request(msg)
		if status != "500" || !strings.Contains(body, "problem with its object store") || strings.Contains(body, "the-bucket") {
			t.Errorf("%s = %s %q, want 500 for a problem of the object store without the name of the bucket", name, status, body)
		}
	}
	if status, _ := env.request(shardRequest("2", "known", "second")); status != "500" {
		t.Errorf("write to a known line = %s, want 500", status)
	}
}

func TestApp_OverwriteFalseGives409(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	create := func(body string) string {
		msg := shardRequest("0", "once", body)
		msg.Header.Set("overwrite", "false")
		status, _ := env.request(msg)
		return status
	}

	if status := create("first"); status != "200" {
		t.Fatalf("first create = %s, want 200", status)
	}
	if status := create("second"); status != "409" {
		t.Fatalf("second create = %s, want 409", status)
	}
	if _, body := env.read("once"); body != "first" {
		t.Errorf("object = %q, want the first content", body)
	}
}

// An object that does not fit into one NATS reply gives 413, and everything that
// can be written through NimbusDb can also be read back.
func TestApp_ObjectSizeLimits(t *testing.T) {
	const maxPayload = 8192
	env := startApp(t, &natsserver.Options{MaxPayload: maxPayload}, nil, Options{})

	env.s3.Put("bucket", "too-large/0.bin", make([]byte, maxPayload))
	if status, body := env.read("too-large"); status != "413" || len(body) > 200 {
		t.Errorf("read of an oversize object = %s with %d bytes, want 413", status, len(body))
	}

	// Find the largest body NATS lets a client send together with the request headers.
	var largest string
	for size := maxPayload; ; size-- {
		largest = strings.Repeat("x", size)
		reply, err := env.client.RequestMsg(shardRequest("0", "largest", largest), testWait)
		if errors.Is(err, nats.ErrMaxPayload) {
			continue
		}
		if err != nil || reply.Header.Get("nimbusStatus") != "200" {
			t.Fatalf("write of %d bytes: reply %v, error %v", size, reply, err)
		}
		break
	}
	if status, body := env.read("largest"); status != "200" || body != largest {
		t.Errorf("read of the largest writable object = %s with %d bytes, want 200 with %d bytes", status, len(body), len(largest))
	}
}

func TestNew_FailsWhenNATSIsUnreachable(t *testing.T) {
	server := startNATS(t, 0, &natsserver.Options{})
	port := server.Addr().(*net.TCPAddr).Port
	server.Shutdown()
	server.WaitForShutdown()

	cfg := testConfig(fmt.Sprintf("nats://admin:secretpassword@127.0.0.1:%d", port), startS3(t))
	_, err := New(t.Context(), cfg, Options{})
	if err == nil || !strings.Contains(err.Error(), "failed to connect to NATS at nats://xxxxx@127.0.0.1") {
		t.Fatalf("New error = %v, want a NATS connection failure with a redacted URL", err)
	}
	if strings.Contains(err.Error(), "secretpassword") {
		t.Errorf("error %q contains the NATS password", err)
	}
}

// assertNoClients fails unless the app has closed its NATS connection.
func assertNoClients(t *testing.T, server *natsserver.Server) {
	t.Helper()
	eventually(t, "the app to close its NATS connection", func() bool { return server.NumClients() == 0 })
}

// The object store says no: that does not get better by waiting, so the start fails, and
// the error says which bucket and which setting to look at.
func TestNew_FailsWhenTheBucketCannotBeUsed(t *testing.T) {
	tests := map[string]func(fake *s3fake.Server){
		"no bucket": func(fake *s3fake.Server) { fake.DeleteBucket("bucket") },
	}
	for _, code := range []string{"AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidArgument"} {
		tests[code] = func(fake *s3fake.Server) {
			fake.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
				s3fake.WriteError(w, http.StatusForbidden, code)
				return true
			})
		}
	}
	for name, breakStore := range tests {
		t.Run(name, func(t *testing.T) {
			server, fake := startNATS(t, 0, &natsserver.Options{}), startS3(t)
			breakStore(fake)

			_, err := New(t.Context(), testConfig(server.ClientURL(), fake), Options{})
			if err == nil || !strings.Contains(err.Error(), `"bucket"`) || !strings.Contains(err.Error(), "blob.bucket (BLOB_BUCKET)") {
				t.Fatalf("New error = %v, want one that names the bucket and the setting", err)
			}
			// A denied access has two possible causes, and the error names both
			hinted := strings.Contains(err.Error(), "s3:GetObject") && strings.Contains(err.Error(), "s3:ListBucket")
			if hinted != (name == "AccessDenied") {
				t.Errorf("New error = %v, want both permissions named exactly when the access is denied", err)
			}
			assertNoClients(t, server)
		})
	}
}

func TestNew_FailsWhenTheStorageClientCannotBeCreated(t *testing.T) {
	server := startNATS(t, 0, &natsserver.Options{})
	cfg := testConfig(server.ClientURL(), startS3(t))
	cfg.Blob.Endpoint = "localhost/path"

	_, err := New(t.Context(), cfg, Options{})
	if err == nil || !strings.Contains(err.Error(), "failed to create blob client") {
		t.Fatalf("New error = %v, want a blob client failure", err)
	}
	assertNoClients(t, server)
}

// Without a clear answer the server starts and says 503 until the object store is back.
func TestNew_StartsWhileTheObjectStoreIsDown(t *testing.T) {
	server, fake := startNATS(t, 0, &natsserver.Options{}), startS3(t)
	var down atomic.Bool
	down.Store(true)
	fake.Intercept(func(w http.ResponseWriter, _ *http.Request) bool {
		if down.Load() {
			s3fake.WriteError(w, http.StatusServiceUnavailable, "SlowDown")
		}
		return down.Load()
	})
	env := &environment{t: t, nats: server, s3: fake, cfg: testConfig(server.ClientURL(), fake)}
	app, err := New(t.Context(), env.cfg, Options{})
	if err != nil {
		t.Fatalf("New failed while the object store was down: %v", err)
	}
	stopAtEnd(t, app)
	env.app, env.client = app, connect(t, server.ClientURL())

	if status, _ := env.write("file", "data"); status != "503" {
		t.Errorf("write while the object store is down = %s, want 503", status)
	}
	down.Store(false)
	if status, _ := env.write("file", "data"); status != "200" {
		t.Errorf("write after the object store came back = %s, want 200", status)
	}
}

// An object store that never answers holds up the start for db.requestTimeout, not longer.
func TestNew_BucketCheckEndsWithTheRequestTimeout(t *testing.T) {
	server, fake := startNATS(t, 0, &natsserver.Options{}), startS3(t)
	fake.Intercept(func(_ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done()
		return true
	})
	cfg := testConfig(server.ClientURL(), fake)
	cfg.Db.RequestTimeout = 50 * time.Millisecond

	// The test itself gives up later, so that it cannot hang
	ctx, cancel := context.WithTimeout(t.Context(), testWait)
	defer cancel()
	app, err := New(ctx, cfg, Options{})
	if err != nil || ctx.Err() != nil {
		t.Fatalf("New error = %v, context error = %v, want a start after the limit of the check", err, ctx.Err())
	}
	stopAtEnd(t, app)
}

func TestNew_FailsWhenASubscriptionIsDenied(t *testing.T) {
	server := startNATS(t, 0, &natsserver.Options{Users: []*natsserver.User{{
		Username: "nimbus", Password: "secret",
		Permissions: &natsserver.Permissions{Subscribe: &natsserver.SubjectPermission{Deny: []string{"nimbus.shards.1.op"}}},
	}}})
	port := server.Addr().(*net.TCPAddr).Port
	cfg := testConfig(fmt.Sprintf("nats://nimbus:secret@127.0.0.1:%d", port), startS3(t))
	cfg.ShardCount = 2

	_, err := New(t.Context(), cfg, Options{})
	if !errors.Is(err, nats.ErrPermissionViolation) {
		t.Fatalf("New error = %v, want a permission violation", err)
	}
	assertNoClients(t, server)
}

func TestNew_FailsWhenHTTPPortIsTaken(t *testing.T) {
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer func() { _ = listener.Close() }()
	server := startNATS(t, 0, &natsserver.Options{})
	cfg := testConfig(server.ClientURL(), startS3(t))
	cfg.HealthPort = listener.Addr().(*net.TCPAddr).Port

	_, err = New(t.Context(), cfg, Options{})
	if err == nil || !strings.Contains(err.Error(), "failed to start health server") {
		t.Fatalf("New error = %v, want a health server failure", err)
	}
	assertNoClients(t, server)
}

// userCreds returns the content of a NATS creds file with a fresh key.
func userCreds(t *testing.T) string {
	t.Helper()
	user, err := nkeys.CreateUser()
	if err != nil {
		t.Fatalf("CreateUser failed: %v", err)
	}
	seed, err := user.Seed()
	if err != nil {
		t.Fatalf("Seed failed: %v", err)
	}
	return "-----BEGIN NATS USER JWT-----\neyJ0eXAiOiJKV1QifQ.e30.c2ln\n------END NATS USER JWT------\n\n" +
		"-----BEGIN USER NKEY SEED-----\n" + string(seed) + "\n------END USER NKEY SEED------\n"
}

// Credentials are passed to NATS when configured: a broken creds file stops the start,
// a valid one and none at all both connect to a server without authentication.
func TestNew_UsesNATSCredsWhenSet(t *testing.T) {
	server := startNATS(t, 0, &natsserver.Options{})
	natsURL := server.ClientURL()
	connectWith := func(creds string) error {
		cfg := testConfig(natsURL, startS3(t))
		cfg.NATS.Creds = creds
		app, err := New(t.Context(), cfg, Options{})
		if err == nil {
			err = app.Shutdown()
		}
		return err
	}

	if err := connectWith(""); err != nil {
		t.Errorf("without creds: %v", err)
	}
	if err := connectWith(userCreds(t)); err != nil {
		t.Errorf("with valid creds: %v", err)
	}
	if err := connectWith("not a creds file"); err == nil || !strings.Contains(err.Error(), "failed to connect to NATS") {
		t.Errorf("with broken creds: error = %v, want a connection failure", err)
	}
}

func TestOnError_HandlesErrorsWithAndWithoutSubscription(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	env.app.onError(env.app.nc, nil, errors.New("connection level"))
	env.app.onError(env.app.nc, &nats.Subscription{Subject: "nimbus.shards.0.op"}, nats.ErrSlowConsumer)

	if status, _ := env.write("file", "x"); status != "200" {
		t.Errorf("write after asynchronous errors = %s, want 200", status)
	}
}

// drainNATS must respect the shutdown limit even if nats.go never reports the close.
func TestDrainNATS_StopsWaitingAtTheLimit(t *testing.T) {
	server := startNATS(t, 0, &natsserver.Options{})
	a := &App{nc: connect(t, server.ClientURL()), closed: make(chan struct{})}

	err := a.drainNATS(canceledContext())
	if err == nil || !strings.Contains(err.Error(), "shutdown limit reached") {
		t.Fatalf("drainNATS error = %v, want the shutdown limit", err)
	}
}

// drainNATS still ends when the connection cannot be drained because it is closed already.
func TestDrainNATS_AfterTheConnectionWasClosed(t *testing.T) {
	env := startApp(t, &natsserver.Options{}, nil, Options{})
	env.app.nc.Close()
	receive(t, env.app.closed, "the closed handler")

	if err := env.app.drainNATS(context.Background()); err != nil {
		t.Fatalf("drainNATS failed: %v", err)
	}
}

// authOptions returns NATS server options with one user.
func authOptions(password string) *natsserver.Options {
	return &natsserver.Options{Users: []*natsserver.User{{Username: "nimbus", Password: password}}}
}

// The NATS server can refuse the credentials of NimbusDb several times in a row, for
// example while its accounts are being changed. nats.go gives up after the second
// identical authentication error by default; NimbusDb must keep trying until its
// credentials are accepted again.
func TestApp_KeepsReconnectingAfterRepeatedAuthErrors(t *testing.T) {
	var attempts atomic.Int32
	natsServer := startNATS(t, 0, authOptions("secret"))
	port := natsServer.Addr().(*net.TCPAddr).Port
	cfg := testConfig(fmt.Sprintf("nats://nimbus:secret@127.0.0.1:%d", port), startS3(t))
	app, err := New(t.Context(), cfg, Options{NATSOptions: []nats.Option{
		nats.CustomReconnectDelay(func(int) time.Duration {
			attempts.Add(1)
			return time.Millisecond
		}),
	}})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	stopAtEnd(t, app)

	// The server comes back and no longer accepts the password.
	natsServer.Shutdown()
	natsServer.WaitForShutdown()
	natsServer = startNATS(t, port, authOptions("rotated"))
	eventually(t, "the server to refuse the app", func() bool { return natsServer.NumClients() == 0 && !app.Ready() })
	before := attempts.Load()
	eventually(t, "several refused reconnect attempts", func() bool { return attempts.Load() > before+20 })
	if app.nc.IsClosed() {
		t.Fatal("the NATS connection was closed after authentication errors")
	}

	// The old password is valid again.
	natsServer.Shutdown()
	natsServer.WaitForShutdown()
	startNATS(t, port, authOptions("secret"))
	eventually(t, "the app to reconnect", app.Ready)
	if err := app.Shutdown(); err != nil {
		t.Errorf("Shutdown after the reconnect failed: %v", err)
	}
}

// lockedBuffer is a bytes.Buffer that several goroutines may write to.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// A clean shutdown ends the NATS connection on purpose. The log must not call that a
// lost connection that is being restored.
func TestShutdown_DoesNotLogAReconnect(t *testing.T) {
	logged := &lockedBuffer{}
	log.Logger = zerolog.New(logged)
	t.Cleanup(quietLog)
	env := startApp(t, &natsserver.Options{}, nil, Options{})

	if err := env.app.Shutdown(); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	output := logged.String()
	if strings.Contains(output, "reconnecting") || strings.Contains(output, `"level":"warn"`) {
		t.Errorf("the log of a clean shutdown talks about reconnecting or warns:\n%s", output)
	}
	if !strings.Contains(output, `"message":"Disconnected from NATS"`) {
		t.Errorf("the log of a clean shutdown does not mention the end of the NATS connection:\n%s", output)
	}
}

// The NATS URL can contain a password. It must not appear in the log, neither while
// connecting nor when the connection is lost and restored.
func TestApp_DoesNotLogTheNATSPassword(t *testing.T) {
	logged := &lockedBuffer{}
	log.Logger = zerolog.New(logged)
	t.Cleanup(quietLog)

	natsServer := startNATS(t, 0, authOptions("secretpassword"))
	port := natsServer.Addr().(*net.TCPAddr).Port
	cfg := testConfig(fmt.Sprintf("nats://nimbus:secretpassword@127.0.0.1:%d,nats://nimbus:secretpassword@localhost:%d", port, port), startS3(t))
	app, err := New(t.Context(), cfg, Options{NATSOptions: []nats.Option{nats.ReconnectWait(time.Millisecond)}})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	stopAtEnd(t, app)

	natsServer.Shutdown()
	natsServer.WaitForShutdown()
	eventually(t, "the app to notice the outage", func() bool { return !app.Ready() })
	startNATS(t, port, authOptions("secretpassword"))
	eventually(t, "the app to reconnect", app.Ready)
	if err := app.Shutdown(); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}

	output := logged.String()
	for _, expected := range []string{"Connected to NATS", "nats://xxxxx@127.0.0.1", "Disconnected from NATS", "Reconnected to NATS"} {
		if !strings.Contains(output, expected) {
			t.Errorf("log does not contain %q", expected)
		}
	}
	if strings.Contains(output, "secretpassword") {
		t.Errorf("log contains the NATS password:\n%s", output)
	}
}

// natsConfServer and natsConfClient are the users of deploy/compose/nats.conf.
const (
	natsConfServer = "nimbusdb-server:throwaway-server-password"
	natsConfClient = "nimbusdb-client:throwaway-client-password"
)

// composeNATSOptions reads deploy/compose/nats.conf, the NATS configuration people
// copy to real deployments.
func composeNATSOptions(t *testing.T) *natsserver.Options {
	t.Helper()
	t.Setenv("NATS_MAX_PAYLOAD", "1048576")
	options, err := natsserver.ProcessConfigFile("../deploy/compose/nats.conf")
	if err != nil {
		t.Fatalf("deploy/compose/nats.conf cannot be read: %v", err)
	}
	options.HTTPPort = 0 // no monitoring port in tests
	return options
}

// startAppWithComposePermissions starts an App on a NATS server with the users and
// permissions of deploy/compose/nats.conf. The returned connection is the one of a client.
func startAppWithComposePermissions(t *testing.T) (*App, *nats.Conn) {
	t.Helper()
	server := startNATS(t, 0, composeNATSOptions(t))
	port := server.Addr().(*net.TCPAddr).Port
	app, err := New(t.Context(), testConfig(fmt.Sprintf("nats://%s@127.0.0.1:%d", natsConfServer, port), startS3(t)), Options{})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	stopAtEnd(t, app)
	return app, connect(t, fmt.Sprintf("nats://%s@127.0.0.1:%d", natsConfClient, port))
}

// readLine sends a line read for the key "events" and returns the first messages
// that arrive, as "position=body" and as "final=body" for a message without a
// position, together with the inbox they came to.
func readLine(t *testing.T, client *nats.Conn, messages int) ([]string, *nats.Subscription) {
	t.Helper()
	msg := shardRequest("3", "events", "")
	msg.Reply = nats.NewInbox()
	inbox, err := client.SubscribeSync(msg.Reply)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	if err := client.PublishMsg(msg); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	var got []string
	for range messages {
		reply, err := inbox.NextMsg(testWait)
		if err != nil {
			t.Fatalf("message %d of the line read did not arrive: %v", len(got)+1, err)
		}
		position := reply.Header.Get("nimbusPosition")
		if position == "" {
			position = "final"
		}
		got = append(got, position+"="+string(reply.Data))
	}
	return got, inbox
}

// Lines work through the whole stack: the real storage client, and a NATS user that
// may only reply, with the limit of replies a page needs.
func TestApp_LineWriteAndRead(t *testing.T) {
	app, client := startAppWithComposePermissions(t)
	for i, body := range []string{"one", "two", "three"} {
		reply, err := client.RequestMsg(shardRequest("2", "events", body), testWait)
		if err != nil || string(reply.Data) != fmt.Sprintf(`{"error":"","status":200,"position":%d}`, i+1) {
			t.Fatalf("line write %d = %v, error %v", i+1, reply, err)
		}
	}

	page, _ := readLine(t, client, 4)
	if got := strings.Join(page, ","); got != `1=one,2=two,3=three,final={"error":"","status":200,"next":4,"end":true}` {
		t.Fatalf("line read = %s", got)
	}

	_, scraped := httpGet(t, app.HTTPAddr(), "/metrics")
	for _, line := range []string{
		`nimbusdb_requests_total{operation="line_write",status="200"} 3`,
		`nimbusdb_requests_total{operation="line_read",status="200"} 1`,
		`nimbusdb_line_read_objects_total 3`,
		`nimbusdb_line_read_pages_total 1`,
		`nimbusdb_line_end_searches_total 1`,
		`nimbusdb_cache_misses_total{cache="manifest"} 1`,
		`nimbusdb_cache_hits_total{cache="manifest"} 3`,
		`nimbusdb_reply_permission_errors_total 0`,
	} {
		if !strings.Contains(scraped, line+"\n") {
			t.Errorf("/metrics has no line %q", line)
		}
	}
}

// A client may keep one inbox for all pages of a line. With a limit of replies for
// each request (allow_responses) NATS would cut a later page off, because it counts
// for each reply subject and not for each request.
func TestApp_OneInboxForAllPagesOfALine(t *testing.T) {
	_, client := startAppWithComposePermissions(t)
	const objects = 1100
	for i := 1; i <= objects; i++ {
		reply, err := client.RequestMsg(shardRequest("2", "events", fmt.Sprintf("o%d", i)), testWait)
		if err != nil || reply.Header.Get("nimbusStatus") != "200" {
			t.Fatalf("line write %d: %v %v", i, reply, err)
		}
	}
	inboxName := nats.NewInbox()
	inbox, err := client.SubscribeSync(inboxName)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	from := 1
	for page := 1; from <= objects; page++ {
		msg := shardRequest("3", "events", "")
		msg.Header.Set("from", strconv.Itoa(from))
		msg.Header.Set("limit", "500")
		msg.Reply = inboxName
		if err := client.PublishMsg(msg); err != nil {
			t.Fatalf("publish failed: %v", err)
		}
		got := 0
		for {
			reply, err := inbox.NextMsg(testWait)
			if err != nil {
				t.Fatalf("page %d (from %d): got %d objects, then no further message: %v", page, from, got, err)
			}
			if reply.Header.Get("nimbusPosition") == "" {
				break
			}
			got++
		}
		from += got
	}
}

// The same for point requests: a client that reads all replies on one fixed subject
// gets every one of them, also after a line read on that subject.
func TestApp_OneInboxForManyRequests(t *testing.T) {
	_, client := startAppWithComposePermissions(t)
	inboxName := nats.NewInbox()
	inbox, err := client.SubscribeSync(inboxName)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	// One line read with one object on the same subject: two replies to one request
	if reply, err := client.RequestMsg(shardRequest("2", "events", "x"), testWait); err != nil || reply.Header.Get("nimbusStatus") != "200" {
		t.Fatalf("line write: %v %v", reply, err)
	}
	read := shardRequest("3", "events", "")
	read.Reply = inboxName
	if err := client.PublishMsg(read); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	for range 2 {
		if _, err := inbox.NextMsg(testWait); err != nil {
			t.Fatalf("line read: %v", err)
		}
	}
	for i := 1; i <= 3000; i++ {
		msg := shardRequest("0", "point", "v")
		msg.Reply = inboxName
		if err := client.PublishMsg(msg); err != nil {
			t.Fatalf("publish failed: %v", err)
		}
		if _, err := inbox.NextMsg(testWait); err != nil {
			t.Fatalf("point write %d got no reply: %v", i, err)
		}
	}
}

// requestCount adds up nimbusdb_requests_total over all operations and statuses.
func requestCount(t *testing.T, app *App) int {
	t.Helper()
	_, scraped := httpGet(t, app.HTTPAddr(), "/metrics")
	total := 0
	for line := range strings.SplitSeq(scraped, "\n") {
		if name, value, found := strings.Cut(line, " "); found && strings.HasPrefix(name, "nimbusdb_requests_total{") {
			count, _ := strconv.Atoi(value)
			total += count
		}
	}
	return total
}

// The server may publish to inboxes only. A request that names another reply subject
// is carried out, but its reply is refused by NATS and reaches nobody: here the reply
// subject is the one the server itself listens on, so a reply that got through would
// come back to it as a second request. The refusal is counted and logged, because
// the client that waits cannot tell why nothing comes.
func TestApp_ReplyOutsideTheInboxesIsRefusedAndCounted(t *testing.T) {
	logged := &lockedBuffer{}
	log.Logger = zerolog.New(logged)
	t.Cleanup(quietLog)
	app, client := startAppWithComposePermissions(t)

	msg := shardRequest("0", "key", "value")
	msg.Reply = "nimbus.shards.0.op"
	if err := client.PublishMsg(msg); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	eventually(t, "the refused reply in the metrics", func() bool {
		_, scraped := httpGet(t, app.HTTPAddr(), "/metrics")
		return strings.Contains(scraped, "nimbusdb_reply_permission_errors_total 1\n")
	})
	if !strings.Contains(strings.ToLower(logged.String()), "permissions violation for publish") {
		t.Errorf("log = %s, want the refused publish", logged.String())
	}

	// The server still works, and it has seen two requests: the one above and this
	// one. A third would be the reply that should not have got through.
	if reply, err := client.RequestMsg(shardRequest("1", "key", ""), testWait); err != nil || string(reply.Data) != "value" {
		t.Fatalf("read = %v, %v, want the value that was written", reply, err)
	}
	eventually(t, "both requests in the metrics", func() bool { return requestCount(t, app) >= 2 })
	if got := requestCount(t, app); got != 2 {
		t.Errorf("the server counted %d requests, want 2: the refused reply reached it", got)
	}
}

// The NATS configuration of the local stack is what people copy to real deployments.
// The server's user may publish to inboxes and nowhere else, and it has no
// allow_responses: that would limit the replies for each reply subject, see the file.
func TestComposeNATSConfig_ServerMayPublishToInboxesOnly(t *testing.T) {
	for _, user := range composeNATSOptions(t).Users {
		if user.Username != "nimbusdb-server" {
			continue
		}
		publish := user.Permissions.Publish
		if publish == nil || !slices.Equal(publish.Allow, []string{"_INBOX.>"}) || len(publish.Deny) != 0 {
			t.Errorf("publish permission of nimbusdb-server = %+v, want allow [_INBOX.>] and nothing else", publish)
		}
		if user.Permissions.Response != nil {
			t.Errorf("nimbusdb-server has allow_responses %+v, want none", user.Permissions.Response)
		}
		return
	}
	t.Error("deploy/compose/nats.conf has no user nimbusdb-server")
}
