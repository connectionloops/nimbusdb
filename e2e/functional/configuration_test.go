package functional

import (
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// exitLimit is how long a server may take to notice that it cannot work.
const exitLimit = 60 * time.Second

// TestInvalidSettingsFailStartup covers the rules of the configuration table. A wrong value must stop the server
// instead of being ignored, wrapped around or replaced.
func TestInvalidSettingsFailStartup(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	// The same lab with valid settings works, so each failure below is due to the one setting it changes.
	lab.StartServer(nil)
	for name, values := range map[string][]string{
		"SHARD_COUNT":                           {"0", "257", "65537", "-1", "many"},
		"HEALTH_PORT":                           {"0", "65536"},
		"LOG_LEVEL":                             {"loud"},
		"BLOB_ENDPOINT":                         {""},
		"BLOB_ACCESS_KEY_ID":                    {""},
		"BLOB_SECRET_ACCESS_KEY":                {"", "wrong-secret"},
		"BLOB_DELETE_MARKER_CLEANUP_DELAY_DAYS": {"0", "366"},
		"BLOB_NON_CURRENT_VERSION_CLEANUP_DELAY_DAYS": {"0", "366"},
		"NATS_SUBJECT_PREFIX":                         {"a..b", ".a", "a."},
		"NATS_DRAIN_TIMEOUT":                          {"25", "0s"},
		"DB_WORKER_COUNT":                             {"0", "4097"},
		"DB_WORKER_QUEUE_SIZE":                        {"0", "65537"},
		"DB_REQUEST_TIMEOUT":                          {"10", "0s", "-1s"},
	} {
		for _, value := range values {
			t.Run(name+"="+value, func(t *testing.T) {
				if code := lab.For(t).LaunchServer(harness.Env{name: value}).ExitCode(exitLimit); code == 0 {
					t.Error("the server ended with exit code 0, want a failure")
				}
			})
		}
	}
	t.Run("storage unreachable", func(t *testing.T) {
		// Port 1 refuses connections, so this does not wait for a timeout.
		if code := lab.For(t).LaunchServer(harness.Env{"BLOB_ENDPOINT": "storage:1"}).ExitCode(exitLimit); code == 0 {
			t.Error("the server ended with exit code 0, want a failure")
		}
	})
}

// TestShardCountSetting covers the default and both ends of the allowed range.
func TestShardCountSetting(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	for value, want := range map[string]int{"": 16, "1": 1, "256": 256} {
		t.Run("SHARD_COUNT="+value, func(t *testing.T) {
			db := lab.For(t).StartServer(harness.Env{"SHARD_COUNT": value, "NATS_SUBJECT_PREFIX": "count" + value}).Connect()
			if db.Shards != want {
				t.Fatalf("the server has %d shards, want %d", db.Shards, want)
			}
			bucket := db.NewBucket()
			db.Write(bucket, "last", []byte("x"), harness.OnShard(want-1)).Succeeds()
			db.Read(bucket, "last", harness.OnShard(want)).HasNoResponder()
		})
	}
}

// TestSubjectPrefixSeparatesServers proves that two databases can share one NATS server.
func TestSubjectPrefixSeparatesServers(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	db := lab.StartServer(harness.Env{"NATS_SUBJECT_PREFIX": "team-a.nimbus"}).Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "f", []byte("x")).Succeeds()

	other := db.For(t)
	other.SubjectPrefix = "nimbus"
	other.Read(bucket, "f").HasNoResponder()
}

// TestForeignVariablesAreIgnored proves that variables such as DB or NATS, which other tools set, do no harm.
func TestForeignVariablesAreIgnored(t *testing.T) {
	t.Parallel()
	harness.NewLab(t).StartServer(harness.Env{"DB": "x", "NATS": "x", "BLOB": "x", "DB_UNKNOWN": "x", "NATS_SHUTDOWN_GRACE_PERIOD": "x"})
}

// TestConfigurationFile covers the YAML file: it is read, variables win over it, and mistakes in it are errors.
func TestConfigurationFile(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	const valid = "shardCount: 3\nnats:\n  subjectPrefix: fromfile\ndb:\n  workerCount: 2\n"

	t.Run("is read", func(t *testing.T) {
		server := lab.For(t).LaunchServerWithFile(valid, harness.Env{"NATS_SUBJECT_PREFIX": "file"})
		server.WaitUntilReady()
		if shards := server.Connect().Shards; shards != 3 {
			t.Errorf("the server has %d shards, the file says 3", shards)
		}
	})
	t.Run("variables win", func(t *testing.T) {
		server := lab.For(t).LaunchServerWithFile(valid, harness.Env{"NATS_SUBJECT_PREFIX": "both", "SHARD_COUNT": "5"})
		server.WaitUntilReady()
		if shards := server.Connect().Shards; shards != 5 {
			t.Errorf("the server has %d shards, SHARD_COUNT says 5", shards)
		}
	})
	for title, yaml := range map[string]string{
		"unknown key":           "shardCuont: 3\n",
		"unknown nested key":    "db:\n  channelBufferSize: 256\n",
		"broken YAML":           "shardCount: [\n",
		"duration without unit": "db:\n  requestTimeout: 10\n",
		"value out of range":    "shardCount: 257\n",
	} {
		t.Run(title, func(t *testing.T) {
			if code := lab.For(t).LaunchServerWithFile(yaml, nil).ExitCode(exitLimit); code == 0 {
				t.Error("the server ended with exit code 0, want a failure")
			}
		})
	}
	t.Run("missing file", func(t *testing.T) {
		if code := lab.For(t).LaunchServer(nil, "-config", "/no/such/file.yml").ExitCode(exitLimit); code == 0 {
			t.Error("the server ended with exit code 0, want a failure")
		}
	})
}

// TestCommandLine covers the two arguments that do not start a server.
func TestCommandLine(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	t.Run("--version", func(t *testing.T) {
		lab := lab.For(t)
		versions := lab.StartServer(nil).HTTP.Metrics().LabelValues(buildInfo, "version")
		command := lab.LaunchServer(nil, "--version")
		if code := command.ExitCode(exitLimit); code != 0 {
			t.Errorf("exit code %d, want 0", code)
		}
		for version := range versions {
			if output := command.Output(); !strings.Contains(output, version) {
				t.Errorf("--version prints %q, which lacks the version %q from the metrics", output, version)
			}
		}
	})
	t.Run("--mode distributed", func(t *testing.T) {
		if code := lab.For(t).LaunchServer(nil, "--mode", "distributed").ExitCode(exitLimit); code == 0 {
			t.Error("the server ended with exit code 0, want a failure")
		}
	})
}
