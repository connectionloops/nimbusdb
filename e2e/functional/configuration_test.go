package functional

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"

	"github.com/minio/minio-go/v7"
)

// TestInvalidSettingsFailStartup covers the rules of the configuration table. A wrong value must stop the server
// instead of being ignored, wrapped around or replaced.
func TestInvalidSettingsFailStartup(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	// The same call without changes works, so each failure below is due to the one setting it changes.
	server.Accepts(t, harness.Launch{})
	for name, values := range map[string][]string{
		"SHARD_COUNT":            {"0", "257", "65537", "-1", "many", "3.0"},
		"HEALTH_PORT":            {"0", "65536"},
		"LOG_LEVEL":              {"loud", "fatal", "panic", "1"},
		"BLOB_ENDPOINT":          {"", "http://storage:9000", "storage:9000/path"},
		"BLOB_ACCESS_KEY_ID":     {""},
		"BLOB_SECRET_ACCESS_KEY": {"", "wrong-secret"},
		"BLOB_USE_SSL":           {"maybe"},
		"NATS_URL":               {"nats://", "nats://nats:4222,", "nats://nats:4222,user:password@nats:4222"},
		// Watch out: the nats command line tool uses this variable for a path.
		"NATS_CREDS":              {"/run/secrets/nimbusdb.creds"},
		"NATS_SUBJECT_PREFIX":     {"a..b", ".a", "a.", "a.*", ">", "a b", "$SYS", "nimbüs", "数据", "a/b"},
		"SHUTDOWN_TIMEOUT":        {"25", "0s", "999us", "1d", "1 s", "s"},
		"DB_WORKER_COUNT":         {"0", "4097"},
		"DB_WORKER_QUEUE_SIZE":    {"0", "65537"},
		"DB_REQUEST_TIMEOUT":      {"10", "0s", "-1s", "999us"},
		"DB_LINE_READERS":         {"0", "257"},
		"DB_MAX_CONCURRENT_READS": {"0", "65"},
		"DB_POINT_CACHE_MB":       {"-1", "1048577", "1.5", "256MB"},
		"DB_POINT_CACHE_DELAY":    {"60", "-1s", "1h1ns", "1d"},
		"DB_MANIFEST_CACHE_MB":    {"-1", "1048577", "1.5", "64MB"},
	} {
		for _, value := range values {
			t.Run(name+"="+value, func(t *testing.T) {
				t.Parallel()
				server.Refuses(t, harness.Launch{Env: harness.Env{name: value}})
			})
		}
	}
	// Port 1 refuses connections, so these do not wait for a timeout.
	for title, settings := range map[string]harness.Env{
		"NATS unreachable": {"NATS_URL": "nats://nats:1"},
		"HTTP port in use": {"HEALTH_PORT": "8080"},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			server.Refuses(t, harness.Launch{Env: settings})
		})
	}
}

// TestValidSettingsAreAccepted covers both ends of the ranges and the less obvious spellings. Whoever refuses one of
// them breaks a deployment that works today.
func TestValidSettingsAreAccepted(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	for title, settings := range map[string]harness.Env{
		"lowest values": {
			"DB_WORKER_COUNT": "1", "DB_WORKER_QUEUE_SIZE": "1", "SHUTDOWN_TIMEOUT": "1ms", "DB_REQUEST_TIMEOUT": "1ms",
			"DB_LINE_READERS": "1", "DB_MAX_CONCURRENT_READS": "1", "DB_POINT_CACHE_MB": "0", "DB_MANIFEST_CACHE_MB": "0",
			"DB_POINT_CACHE_DELAY": "0s",
		},
		"most workers": {
			"DB_WORKER_COUNT": "4096", "DB_WORKER_QUEUE_SIZE": "1", "SHUTDOWN_TIMEOUT": "1m30s", "DB_REQUEST_TIMEOUT": "1h",
			"DB_LINE_READERS": "256", "DB_MAX_CONCURRENT_READS": "64", "DB_POINT_CACHE_MB": "1048576", "DB_MANIFEST_CACHE_MB": "1048576",
			"DB_POINT_CACHE_DELAY": "1h",
		},
		"longest queue":          {"DB_WORKER_COUNT": "1", "DB_WORKER_QUEUE_SIZE": "65536"},
		"trace":                  {"LOG_LEVEL": "trace"},
		"upper case level":       {"LOG_LEVEL": "WARN"},
		"mixed case level":       {"LOG_LEVEL": "Error"},
		"decimal and fine units": {"DB_REQUEST_TIMEOUT": "1.5s", "SHUTDOWN_TIMEOUT": "1500000us"},
		"finest units":           {"DB_REQUEST_TIMEOUT": "1500000µs", "SHUTDOWN_TIMEOUT": "1500000000ns"},
		"units together":         {"DB_REQUEST_TIMEOUT": "1h2m3s500ms"},
		"plain storage":          {"BLOB_USE_SSL": "false"},
		"highest port":           {"HEALTH_PORT": "65535"},
		"variables of other tools": {"DB": "x", "NATS": "x", "BLOB": "x", "DB_UNKNOWN": "x", "NATS_SHUTDOWN_GRACE_PERIOD": "x",
			"BLOB_DELETE_MARKER_CLEANUP_DELAY_DAYS": "x"},
		"NATS without a scheme":   {"NATS_URL": "nats:4222"},
		"first NATS is down":      {"NATS_URL": "nats://nats:1,nats://nats:4222"},
		"second without a scheme": {"NATS_URL": "nats://nats:1,nats:4222"},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			server.Accepts(t, harness.Launch{Env: settings})
		})
	}
}

// TestInvalidBucketNamesFailStartup proves that the name is checked against the strict S3 rules, and that a missing one is not
// replaced by a default. The storage is unreachable here. A server that only asks the storage gets no answer and starts.
func TestInvalidBucketNamesFailStartup(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	settings := func(bucket string) harness.Launch {
		return harness.Launch{Env: harness.Env{"BLOB_BUCKET": bucket, "BLOB_ENDPOINT": "storage:1"}}
	}
	server.Accepts(t, settings("nimbus-data"))
	for title, bucket := range map[string]string{
		"missing":          "",
		"two characters":   "ab",
		"64 characters":    strings.Repeat("a", 64),
		"upper case":       "Nimbus-data",
		"underscore":       "nimbus_data",
		"IP address":       "192.168.1.1",
		"two dots":         "nimbus..data",
		"dot and hyphen":   "nimbus.-data",
		"hyphen and dot":   "nimbus-.data",
		"starts with dash": "-nimbus",
		"ends with dash":   "nimbus-",
		"starts with dot":  ".nimbus",
		"ends with dot":    "nimbus.",
		"slash":            "nimbus/data",
		"traversal":        "../nimbus",
		"space inside":     "nimbus data",
		"Unicode":          "nimbüs",
		"control":          "nimbus\x01data",
		"storage internal": ".minio.sys",
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			server.Refuses(t, settings(bucket))
		})
	}
}

// TestValidBucketNames starts servers with every kind of name that the rules allow.
func TestValidBucketNames(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	storage := server.Connect().Storage
	for _, bucket := range []string{
		"abc", "123", "0-0", "1.2.3", "9lives", "a--b", "a-1.b-2.c-3", "v1.2.3.4.5",
		strings.Repeat("9", 63), "a" + strings.Repeat("-", 61) + "z", strings.Repeat("a.", 31) + "a",
	} {
		t.Run(bucket, func(t *testing.T) {
			if err := storage.Client.MakeBucket(t.Context(), bucket, minio.MakeBucketOptions{}); err != nil {
				t.Fatal(err)
			}
			db := server.Accepts(t, harness.Launch{Env: harness.Env{"BLOB_BUCKET": bucket}})
			db.Write("f", []byte("x")).IsAcknowledged()
			db.Storage.Holds(harness.Point("f"), []byte("x"))
		})
	}
}

// TestDefaults measures the default limits: 64 workers, 16 waiting requests each, 10 s for a request.
func TestDefaults(t *testing.T) {
	t.Parallel()
	const workers, queueSize, requestTimeout = 64, 16, 10 * time.Second
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(nil).Connect()
	gate.Close()

	// Requests for one object share a worker: one runs, 16 wait, the rest is refused.
	one := load.NewAudit(t, db.Conn, 100)
	for range 1 + queueSize + 5 {
		one.MustSubmit(t, db.ReadRequest("one"), nil)
	}
	db.HTTP.WaitForMetrics("one worker and its queue are full", func(metrics harness.Metrics) error {
		refused := metrics.Value(harness.RequestsTotal, harness.Labels{"status": "503"})
		if running, waiting := metrics.Value(harness.InFlightRequests, nil), metrics.Value(harness.QueuedRequests, nil); running != 1 || waiting != queueSize || refused != 5 {
			return fmt.Errorf("%v run, %v wait, %v were refused; want 1, %d and 5", running, waiting, refused, queueSize)
		}
		return nil
	})
	// So many objects reach every worker, whatever function spreads them.
	many := load.NewAudit(t, db.Conn, 2000)
	for i := range 2000 {
		many.MustSubmit(t, db.ReadRequest(fmt.Sprintf("many-%d", i)), nil)
	}
	db.HTTP.WaitForMetrics("all workers are busy", func(metrics harness.Metrics) error {
		if running := metrics.Value(harness.InFlightRequests, nil); running != workers {
			return fmt.Errorf("%v requests are in flight, want %d", running, workers)
		}
		return nil
	})
	// Fewer are possible for a moment, while connections are made.
	if atStorage := gate.Waiting(); atStorage == 0 || atStorage > workers {
		t.Errorf("%d requests are at the storage at the same time, want 1 to %d", atStorage, workers)
	}

	result := one.Finish(requestTimeout + 5*time.Second)
	result.EveryRequestAnsweredOnce(t)
	result.OnlyStatuses(t, harness.Busy)
	if slowest := result.Latencies[harness.Busy].Percentile(100); slowest < requestTimeout-time.Second || slowest > 2*requestTimeout {
		t.Errorf("a stuck request was answered after %v, want about %v", slowest, requestTimeout)
	}
	many.Finish(requestTimeout + 5*time.Second).EveryRequestAnsweredOnce(t)
}

// TestDefaultShutdownTimeout proves that a stuck shutdown ends after 25 s, before Kubernetes would kill the process.
func TestDefaultShutdownTimeout(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m"})
	db := server.Connect()
	holdOneRequest(t, gate, db, 0)

	// The signal arrives at some moment while Terminate runs, so each bound counts from the side that is certain.
	before := time.Now()
	server.Terminate()
	after := time.Now()
	code := server.ExitCode(45 * time.Second)
	if code != 1 || time.Since(before) < 24*time.Second || time.Since(after) > 35*time.Second {
		t.Errorf("exit code %d after %v to %v, want 1 after 25s", code, time.Since(after), time.Since(before))
	}
}

// TestShardCountSetting covers the default and both ends of the allowed range.
func TestShardCountSetting(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	for value, want := range map[string]int{"": 16, "1": 1, "256": 256} {
		t.Run("SHARD_COUNT="+value, func(t *testing.T) {
			t.Parallel()
			db := server.Accepts(t, harness.Launch{Env: harness.Env{"SHARD_COUNT": value}})
			if db.Shards != want {
				t.Fatalf("the server has %d shards, want %d", db.Shards, want)
			}
			db.Write(db.KeyOn(want-1, "last"), []byte("x")).IsAcknowledged()
			db.Read("last", harness.OnShard(want)).HasNoResponder()
		})
	}
}

// TestHealthPortSetting proves that the HTTP server moves, because nothing listens on the default port then.
func TestHealthPortSetting(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).Launch(harness.Launch{HTTPPort: 9123, Env: harness.Env{"HEALTH_PORT": "9123"}})
	server.WaitUntilReady()
}

// TestCommandLine covers the arguments, with one and two dashes.
func TestCommandLine(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	metrics := server.HTTP.Metrics()
	build := slices.Concat(slices.Collect(maps.Keys(metrics.LabelValues(harness.BuildInfo, "version"))),
		slices.Collect(maps.Keys(metrics.LabelValues(harness.BuildInfo, "commit"))))
	for _, arguments := range []struct {
		// flags are the spellings of one argument.
		flags []string
		// output lists words that it has to print. A part of a longer word does not count.
		output []string
	}{
		{[]string{"--version", "-version", "-v"}, build},
		{[]string{"--help", "-help", "-h"}, []string{"config", "mode", "help", "version"}},
	} {
		for _, argument := range arguments.flags {
			t.Run(argument, func(t *testing.T) {
				t.Parallel()
				ended := server.RunToEnd(t, harness.Launch{Args: []string{argument}})
				code, output := ended.Code, ended.Output()
				if code != 0 || output == "" {
					t.Errorf("exit code %d and output %q, want 0 and some text", code, output)
				}
				words := strings.FieldsFunc(output, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("-,:;()[]\"'=|", r) })
				for _, word := range arguments.output {
					if !slices.Contains(words, word) && !slices.Contains(strings.Fields(output), word) {
						t.Errorf("the output %q lacks %q", output, word)
					}
				}
			})
		}
	}
	for _, arguments := range [][]string{{"--mode", "single"}, {"-m", "single"}, {"--mode=single"}} {
		t.Run(strings.Join(arguments, " "), func(t *testing.T) {
			t.Parallel()
			server.Accepts(t, harness.Launch{Args: arguments})
		})
	}
	for _, arguments := range [][]string{
		{"--mode", "distributed"}, {"-m", "distributed"}, {"--mode", "cluster"}, {"--no-such-argument"}, {"start"},
	} {
		t.Run(strings.Join(arguments, " "), func(t *testing.T) {
			t.Parallel()
			server.Refuses(t, harness.Launch{Args: arguments})
		})
	}
}
