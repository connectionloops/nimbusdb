package functional

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// TestInvalidSettingsFailStartup covers the rules of the configuration table. A wrong value must stop the server
// instead of being ignored, wrapped around or replaced.
func TestInvalidSettingsFailStartup(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	// The same call without changes works, so each failure below is due to the one setting it changes.
	server.Accepts(t, harness.Launch{})
	for name, values := range map[string][]string{
		"SHARD_COUNT":                           {"0", "257", "65537", "-1", "many", "3.0"},
		"HEALTH_PORT":                           {"0", "65536"},
		"LOG_LEVEL":                             {"loud", "fatal", "panic", "1"},
		"BLOB_ENDPOINT":                         {"", "http://storage:9000", "storage:9000/path"},
		"BLOB_ACCESS_KEY_ID":                    {""},
		"BLOB_SECRET_ACCESS_KEY":                {"", "wrong-secret"},
		"BLOB_USE_SSL":                          {"maybe"},
		"BLOB_DELETE_MARKER_CLEANUP_DELAY_DAYS": {"0", "366"},
		"BLOB_NON_CURRENT_VERSION_CLEANUP_DELAY_DAYS": {"0", "366"},
		"NATS_URL": {"nats://", "nats://nats:4222,", "nats://nats:4222,user:password@nats:4222"},
		// Watch out: the nats command line tool uses this variable for a path.
		"NATS_CREDS":           {"/run/secrets/nimbusdb.creds"},
		"NATS_SUBJECT_PREFIX":  {"a..b", ".a", "a.", "a.*", ">", "a b", "$SYS", "nimbüs"},
		"NATS_DRAIN_TIMEOUT":   {"25", "0s", "999us"},
		"DB_WORKER_COUNT":      {"0", "4097"},
		"DB_WORKER_QUEUE_SIZE": {"0", "65537"},
		"DB_REQUEST_TIMEOUT":   {"10", "0s", "-1s", "999us"},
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
		"storage unreachable":              {"BLOB_ENDPOINT": "storage:1"},
		"NATS unreachable":                 {"NATS_URL": "nats://nats:1"},
		"TLS to a storage that has no TLS": {"BLOB_USE_SSL": "true"},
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
			"DB_WORKER_COUNT": "1", "DB_WORKER_QUEUE_SIZE": "1", "NATS_DRAIN_TIMEOUT": "1ms", "DB_REQUEST_TIMEOUT": "1ms",
			"BLOB_DELETE_MARKER_CLEANUP_DELAY_DAYS": "1", "BLOB_NON_CURRENT_VERSION_CLEANUP_DELAY_DAYS": "1",
		},
		"most workers": {
			"DB_WORKER_COUNT": "4096", "DB_WORKER_QUEUE_SIZE": "1", "NATS_DRAIN_TIMEOUT": "1m30s", "DB_REQUEST_TIMEOUT": "1h",
			"BLOB_DELETE_MARKER_CLEANUP_DELAY_DAYS": "365", "BLOB_NON_CURRENT_VERSION_CLEANUP_DELAY_DAYS": "365",
		},
		"longest queue":            {"DB_WORKER_COUNT": "1", "DB_WORKER_QUEUE_SIZE": "65536"},
		"trace":                    {"LOG_LEVEL": "trace"},
		"upper case level":         {"LOG_LEVEL": "WARN"},
		"mixed case level":         {"LOG_LEVEL": "Error"},
		"plain storage":            {"BLOB_USE_SSL": "false"},
		"highest port":             {"HEALTH_PORT": "65535"},
		"variables of other tools": {"DB": "x", "NATS": "x", "BLOB": "x", "DB_UNKNOWN": "x", "NATS_SHUTDOWN_GRACE_PERIOD": "x"},
		"NATS without a scheme":    {"NATS_URL": "nats:4222"},
		"first NATS is down":       {"NATS_URL": "nats://nats:1,nats://nats:4222"},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			server.Accepts(t, harness.Launch{Env: settings})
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
	bucket := db.NewBucket()
	gate.Close()

	// Requests for one object share a worker: one runs, 16 wait, the rest is refused.
	one := load.NewAudit(t, db.Conn, 100)
	for range 1 + queueSize + 5 {
		submitRead(t, one, db, bucket, "one")
	}
	db.HTTP.WaitForMetrics("one worker and its queue are full", func(metrics harness.Metrics) error {
		refused := metrics.Value(requests, harness.Labels{"status": "503"})
		if running, waiting := metrics.Value(inFlight, nil), metrics.Value(queued, nil); running != 1 || waiting != queueSize || refused != 5 {
			return fmt.Errorf("%v run, %v wait, %v were refused; want 1, %d and 5", running, waiting, refused, queueSize)
		}
		return nil
	})
	// So many objects reach every worker, whatever function spreads them.
	many := load.NewAudit(t, db.Conn, 2000)
	for i := range 2000 {
		submitRead(t, many, db, bucket, fmt.Sprintf("many-%d", i))
	}
	db.HTTP.WaitForMetrics("all workers are busy", func(metrics harness.Metrics) error {
		if running := metrics.Value(inFlight, nil); running != workers {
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
	if slowest := result.Latencies[harness.Busy].Percentile(100); slowest < requestTimeout-time.Second || slowest > requestTimeout+1500*time.Millisecond {
		t.Errorf("a stuck request was answered after %v, want about %v", slowest, requestTimeout)
	}
	many.Finish(requestTimeout + 5*time.Second).EveryRequestAnsweredOnce(t)
}

// TestDefaultDrainTimeout proves that a stuck shutdown ends after 25 s, before Kubernetes would kill the process.
func TestDefaultDrainTimeout(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": "5m"})
	db := server.Connect()
	holdOneRequest(t, gate, db, db.NewBucket())

	// The signal arrives at some moment while Terminate runs, so each bound counts from the side that is certain.
	before := time.Now()
	server.Terminate()
	after := time.Now()
	code := server.ExitCode(35 * time.Second)
	if code != 1 || time.Since(before) < 24*time.Second || time.Since(after) > 28*time.Second {
		t.Errorf("exit code %d after %v to %v, want 1 after 25s", code, time.Since(after), time.Since(before))
	}
}

// submitRead sends a read without waiting for the reply.
func submitRead(t *testing.T, audit *load.Audit, db *harness.DB, bucket, file string) {
	t.Helper()
	if err := audit.Submit(db.ReadRequest(bucket, file), nil); err != nil {
		t.Fatal(err)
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
			bucket := db.NewBucket()
			db.Write(bucket, "last", []byte("x"), harness.OnShard(want-1)).IsAcknowledged()
			db.Read(bucket, "last", harness.OnShard(want)).HasNoResponder()
		})
	}
}

// TestHealthPortSetting proves that the HTTP server moves, because nothing listens on the default port then.
func TestHealthPortSetting(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).Launch(harness.Launch{HTTPPort: 9123, Env: harness.Env{"HEALTH_PORT": "9123"}})
	server.WaitUntilReady()
}

// TestSubjectPrefixSeparatesServers proves that two databases can share one NATS server. The prefix uses every kind of
// allowed character.
func TestSubjectPrefixSeparatesServers(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(harness.Env{"NATS_SUBJECT_PREFIX": "Team-1_a:b.nimbus"})
	db := server.Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "f", []byte("x")).IsAcknowledged()

	other := db.For(t)
	other.SubjectPrefix = "nimbus"
	other.Read(bucket, "f").HasNoResponder()
}

// fileOnly removes the variables that the harness normally sets, so that the file alone decides.
var fileOnly = harness.Env{
	"NATS_URL": "", "NATS_SUBJECT_PREFIX": "", "HEALTH_PORT": "",
	"BLOB_ENDPOINT": "", "BLOB_ACCESS_KEY_ID": "", "BLOB_SECRET_ACCESS_KEY": "",
}

// completeFile returns a file with every key, which works in a lab without any variable. Changes replace values; their
// keys include the indentation.
func completeFile(prefix string, port int, endpoint string, changes map[string]string) string {
	accessKey, secretKey := harness.StorageLogin()
	lines := []struct{ key, value string }{
		{"shardCount", "3"},
		{"healthPort", strconv.Itoa(port)},
		{"logLevel", "debug"},
		{"blob", ""},
		{"  endpoint", endpoint},
		{"  accessKeyID", accessKey},
		{"  secretAccessKey", secretKey},
		{"  useSSL", "false"},
		{"  deleteMarkerCleanupDelayDays", "2"},
		{"  nonCurrentVersionCleanupDelayDays", "3"},
		{"nats", ""},
		{"  url", "nats://nats:4222"},
		{"  creds", `""`},
		{"  subjectPrefix", prefix},
		{"  natsDrainTimeout", "1s"},
		{"db", ""},
		{"  workerCount", "2"},
		{"  workerQueueSize", "3"},
		{"  requestTimeout", "3s"},
	}
	var yaml strings.Builder
	for _, line := range lines {
		value, changed := changes[line.key]
		if !changed {
			value = line.value
		}
		fmt.Fprintf(&yaml, "%s: %s\n", line.key, value)
	}
	return yaml.String()
}

// TestEverySettingInTheFileHasAnEffect starts a server that knows nothing but its file.
func TestEverySettingInTheFileHasAnEffect(t *testing.T) {
	t.Parallel()
	const requestTimeout = 3 * time.Second
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	launch := func(env harness.Env) *harness.Server {
		server := lab.Launch(harness.Launch{
			Files:    map[string]string{"complete.yml": completeFile("from.file", 9191, lab.StorageAddress(), nil)},
			Args:     []string{"--config", harness.FileDirectory + "/complete.yml"},
			Env:      env,
			HTTPPort: 9191,
		}).WithPrefix("from.file")
		server.WaitUntilReady()
		return server
	}
	server := launch(fileOnly)
	db := server.Connect()
	if db.Shards != 3 {
		t.Errorf("the server has %d shards, the file says 3", db.Shards)
	}
	bucket := db.NewBucket()
	gate.Close()
	audit := load.NewAudit(t, db.Conn, 100)
	for i := range 100 {
		submitRead(t, audit, db, bucket, fmt.Sprint(i))
	}
	db.HTTP.WaitForMetrics("two workers run and each has three requests waiting", func(metrics harness.Metrics) error {
		if running, waiting := metrics.Value(inFlight, nil), metrics.Value(queued, nil); running != 2 || waiting != 6 {
			return fmt.Errorf("%v run and %v wait", running, waiting)
		}
		return nil
	})
	result := audit.Finish(requestTimeout + 5*time.Second)
	result.EveryRequestAnsweredOnce(t)
	if slowest := result.Latencies[harness.Busy].Percentile(100); slowest < requestTimeout-time.Second || slowest > requestTimeout+1500*time.Millisecond {
		t.Errorf("a stuck request was answered after %v, the file says %v", slowest, requestTimeout)
	}
	server.Kill()

	// A second server from the same file shows its natsDrainTimeout of 1s. Its requests never expire by themselves,
	// so it does not matter how long the container engine takes to deliver the signal.
	gate.Open()
	patient := maps.Clone(fileOnly)
	patient["DB_REQUEST_TIMEOUT"] = "5m"
	server = launch(patient)
	holdOneRequest(t, gate, server.Connect(), bucket)
	server.Terminate()
	terminated := time.Now()
	code := server.ExitCode(20 * time.Second)
	if took := time.Since(terminated); code != 1 || took > 10*time.Second {
		t.Errorf("exit code %d after %v, want 1 soon after the 1s of the file, well before the default of 25s", code, took)
	}
}

// TestConfigurationFile covers where the file is found, that every key is checked, that variables win, and that mistakes
// are errors.
func TestConfigurationFile(t *testing.T) {
	t.Parallel()
	const firstPort = 30000
	files := map[string]string{}
	add := func(title, content string) { files[strings.ReplaceAll(title, " ", "-")+".yml"] = content }
	file := func(changes map[string]string) string {
		// Every file has a port and a prefix of its own, so that nothing but the change can make it fail.
		return completeFile(fmt.Sprintf("file-%d", len(files)), firstPort+len(files), "storage:9000", changes)
	}
	files[".config.yml"] = file(nil)
	add("complete", file(nil))

	var broken []string
	// The complete file works, so a server that refuses one wrong value has read that key.
	for key, value := range map[string]string{
		"shardCount": "257", "healthPort": "65536", "logLevel": "loud",
		"  endpoint": "http://storage:9000", "  accessKeyID": "nobody", "  secretAccessKey": "wrong-secret", "  useSSL": "true",
		"  deleteMarkerCleanupDelayDays": "366", "  nonCurrentVersionCleanupDelayDays": "366",
		"  url": "nats://nats:1", "  creds": "/run/secrets/nimbusdb.creds", "  subjectPrefix": "a..b", "  natsDrainTimeout": "0s",
		"  workerCount": "4097", "  workerQueueSize": "65537", "  requestTimeout": "0s",
	} {
		title := "wrong " + strings.TrimSpace(key)
		add(title, file(map[string]string{key: value}))
		broken = append(broken, title)
	}
	for title, change := range map[string][2]string{
		"unknown key":           {"shardCount:", "shardCuont: 3\nshardCount:"},
		"unknown nested key":    {"db:", "db:\n  channelBufferSize: 256"},
		"broken YAML":           {"shardCount:", "broken: [\nshardCount:"},
		"duration without unit": {"requestTimeout: 3s", "requestTimeout: 10"},
		"decimal":               {"shardCount: 3", "shardCount: 3.7"},
		"decimal without need":  {"shardCount: 3", "shardCount: 3.0"},
	} {
		valid := file(nil)
		if !strings.Contains(valid, change[0]) {
			t.Fatalf("%s: the file has no %q to change", title, change[0])
		}
		add(title, strings.Replace(valid, change[0], change[1], 1))
		broken = append(broken, title)
	}
	add("second document", file(nil)+"---\nshardCount: 4\n")
	broken = append(broken, "second document")

	server := harness.CalmLab(t).Launch(harness.Launch{Files: files})
	server.WaitUntilReady()
	path := func(title string) string {
		return harness.FileDirectory + "/" + strings.ReplaceAll(title, " ", "-") + ".yml"
	}
	for _, title := range broken {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			server.Refuses(t, harness.Launch{Env: fileOnly, Args: []string{"-config", path(title)}})
		})
	}
	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		server.Refuses(t, harness.Launch{Args: []string{"-config", path("no such file")}})
	})

	t.Run("in the working directory", func(t *testing.T) {
		t.Parallel()
		// Only the prefix has to be known here, all else comes from the file.
		settings := maps.Clone(fileOnly)
		settings["NATS_SUBJECT_PREFIX"] = "working-directory"
		if shards := server.Accepts(t, harness.Launch{Env: settings, WorkDir: harness.FileDirectory}).Shards; shards != 3 {
			t.Errorf("the server has %d shards, the file says 3", shards)
		}
	})
	for _, argument := range []string{"--config", "-c"} {
		t.Run("variables win, "+argument, func(t *testing.T) {
			t.Parallel()
			launch := harness.Launch{Env: harness.Env{"SHARD_COUNT": "5"}, Args: []string{argument, path("complete")}}
			if shards := server.Accepts(t, launch).Shards; shards != 5 {
				t.Errorf("the server has %d shards, SHARD_COUNT says 5", shards)
			}
		})
	}
}

// TestCommandLine covers the arguments, with one and two dashes.
func TestCommandLine(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(nil)
	versions := slices.Collect(maps.Keys(server.HTTP.Metrics().LabelValues(buildInfo, "version")))
	for _, arguments := range []struct {
		// flags are the spellings of one argument.
		flags []string
		// output is what it has to print.
		output []string
	}{
		{[]string{"--version", "-version", "-v"}, versions},
		{[]string{"--help", "-help", "-h"}, []string{"config", "mode", "help", "version"}},
	} {
		for _, argument := range arguments.flags {
			t.Run(argument, func(t *testing.T) {
				t.Parallel()
				code, output := server.RunToEnd(t, harness.Launch{Args: []string{argument}})
				if code != 0 || output == "" {
					t.Errorf("exit code %d and output %q, want 0 and some text", code, output)
				}
				for _, text := range arguments.output {
					if !strings.Contains(output, text) {
						t.Errorf("the output %q lacks %q", output, text)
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
