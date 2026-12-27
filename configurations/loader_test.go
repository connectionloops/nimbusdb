package configurations

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fullYAML sets every key to a value that differs from its default.
const fullYAML = `
shardCount: 32
healthPort: 9090
logLevel: warn
shutdownTimeout: 5s
blob:
  endpoint: yaml-store:9000
  accessKeyID: yaml-key
  secretAccessKey: yaml-secret
  bucket: yaml-bucket
  useSSL: true
nats:
  url: nats://yaml-nats:4222
  creds: "BEGIN NATS USER JWT yaml"
  subjectPrefix: yaml.prefix
db:
  workerCount: 8
  workerQueueSize: 9
  lineReaders: 3
  maxConcurrentReads: 4
  pointCacheMb: 5
  pointCacheDelay: 90s
  manifestCacheMb: 6
  requestTimeout: 1500ms
`

// fullYAMLConfig returns the configuration that fullYAML describes.
func fullYAMLConfig() Config {
	return Config{
		ShardCount:      32,
		HealthPort:      9090,
		LogLevel:        "warn",
		ShutdownTimeout: 5 * time.Second,
		Blob: BlobConfig{
			Endpoint:        "yaml-store:9000",
			AccessKeyID:     "yaml-key",
			SecretAccessKey: "yaml-secret",
			Bucket:          "yaml-bucket",
			UseSSL:          true,
		},
		NATS: NATSConfig{
			URL:           "nats://yaml-nats:4222",
			Creds:         "BEGIN NATS USER JWT yaml",
			SubjectPrefix: "yaml.prefix",
		},
		Db: DbConfig{
			WorkerCount: 8, WorkerQueueSize: 9, RequestTimeout: 1500 * time.Millisecond,
			LineReaders: 3, MaxConcurrentReads: 4, PointCacheMb: 5, ManifestCacheMb: 6,
			PointCacheDelay: 90 * time.Second,
		},
	}
}

// TestLoad_Defaults checks every default with literal values, so that changing a constant is noticed.
func TestLoad_Defaults(t *testing.T) {
	isolate(t)
	setRequiredEnv(t)

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		ShardCount:      16,
		HealthPort:      8080,
		LogLevel:        "info",
		ShutdownTimeout: 25 * time.Second,
		Blob: BlobConfig{
			Endpoint:        "store:9000",
			AccessKeyID:     "key-id",
			SecretAccessKey: "blob-secret",
			Bucket:          "my-bucket",
		},
		NATS: NATSConfig{
			URL:           "nats://localhost:4222",
			SubjectPrefix: "nimbus",
		},
		Db: DbConfig{
			WorkerCount: 64, WorkerQueueSize: 16, RequestTimeout: 10 * time.Second,
			LineReaders: 16, MaxConcurrentReads: 8, PointCacheMb: 256, ManifestCacheMb: 64,
			PointCacheDelay: time.Minute,
		},
	}
	if *cfg != want {
		t.Errorf("got  %+v\nwant %+v", *cfg, want)
	}
}

// TestLoad_YAML checks every YAML key. All environment variables are present but empty
// here, so it also checks that an empty variable counts as unset.
func TestLoad_YAML(t *testing.T) {
	isolate(t)

	cfg, err := Load(writeFile(t, fullYAML))
	if err != nil {
		t.Fatal(err)
	}
	if want := fullYAMLConfig(); *cfg != want {
		t.Errorf("got  %+v\nwant %+v", *cfg, want)
	}
}

// TestLoad_EnvOverridesYAML checks that each variable changes its own field and nothing else.
func TestLoad_EnvOverridesYAML(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		change func(want *Config)
	}{
		{"SHARD_COUNT", "7", func(c *Config) { c.ShardCount = 7 }},
		{"HEALTH_PORT", "7", func(c *Config) { c.HealthPort = 7 }},
		{"LOG_LEVEL", "error", func(c *Config) { c.LogLevel = "error" }},
		{"BLOB_ENDPOINT", "env:1", func(c *Config) { c.Blob.Endpoint = "env:1" }},
		{"BLOB_ACCESS_KEY_ID", "env", func(c *Config) { c.Blob.AccessKeyID = "env" }},
		{"BLOB_SECRET_ACCESS_KEY", "env", func(c *Config) { c.Blob.SecretAccessKey = "env" }},
		{"BLOB_BUCKET", "env-bucket", func(c *Config) { c.Blob.Bucket = "env-bucket" }},
		{"BLOB_USE_SSL", "false", func(c *Config) { c.Blob.UseSSL = false }},
		{"NATS_URL", "nats://env:1", func(c *Config) { c.NATS.URL = "nats://env:1" }},
		{"NATS_CREDS", testCreds, func(c *Config) { c.NATS.Creds = testCreds }},
		{"NATS_SUBJECT_PREFIX", "env", func(c *Config) { c.NATS.SubjectPrefix = "env" }},
		{"SHUTDOWN_TIMEOUT", "7s", func(c *Config) { c.ShutdownTimeout = 7 * time.Second }},
		{"DB_WORKER_COUNT", "7", func(c *Config) { c.Db.WorkerCount = 7 }},
		{"DB_WORKER_QUEUE_SIZE", "7", func(c *Config) { c.Db.WorkerQueueSize = 7 }},
		{"DB_REQUEST_TIMEOUT", "7ms", func(c *Config) { c.Db.RequestTimeout = 7 * time.Millisecond }},
		{"DB_LINE_READERS", "7", func(c *Config) { c.Db.LineReaders = 7 }},
		{"DB_MAX_CONCURRENT_READS", "7", func(c *Config) { c.Db.MaxConcurrentReads = 7 }},
		{"DB_POINT_CACHE_MB", "7", func(c *Config) { c.Db.PointCacheMb = 7 }},
		{"DB_MANIFEST_CACHE_MB", "7", func(c *Config) { c.Db.ManifestCacheMb = 7 }},
		{"DB_POINT_CACHE_DELAY", "7s", func(c *Config) { c.Db.PointCacheDelay = 7 * time.Second }},
	}
	if len(tests) != len(envNames) {
		t.Errorf("%d variables tested, %d exist", len(tests), len(envNames))
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			t.Setenv(tt.name, tt.value)

			cfg, err := Load(writeFile(t, fullYAML))
			if err != nil {
				t.Fatal(err)
			}
			want := fullYAMLConfig()
			tt.change(&want)
			if *cfg != want {
				t.Errorf("got  %+v\nwant %+v", *cfg, want)
			}
		})
	}
}

// TestLoad_IgnoresOtherEnv checks variables that look related but are not ours, and removed ones.
func TestLoad_IgnoresOtherEnv(t *testing.T) {
	isolate(t)
	setRequiredEnv(t)
	for _, name := range []string{
		"DB", "NATS", "BLOB", "SHARDCOUNT", "NATS_PORT",
		"DB_CHANNEL_BUFFER_SIZE", "BLOB_OPERATION_TIMEOUT", "NATS_SHUTDOWN_GRACE_PERIOD",
	} {
		t.Setenv(name, "x")
	}
	if _, err := Load(""); err != nil {
		t.Errorf("unrelated variables must be ignored, got %v", err)
	}
}

// TestLoad_Limits checks both sides of every limit in the configuration table.
func TestLoad_Limits(t *testing.T) {
	tests := []struct {
		env      string
		key      string // must appear in the error
		accepted []string
		rejected []string
	}{
		{"SHARD_COUNT", "shardCount", []string{"1", "256"}, []string{"0", "257", "-1", "65552", "4294967312"}},
		{"HEALTH_PORT", "healthPort", []string{"1", "65535"}, []string{"0", "65536", "-1"}},
		{"LOG_LEVEL", "logLevel",
			[]string{"trace", "debug", "info", "warn", "error", " INFO "},
			[]string{"fatal", "panic", "verbose", "1", "disabled", " "}},
		{"BLOB_ENDPOINT", "blob.endpoint", []string{"store", "store:9000", "[::1]:9000"},
			[]string{"http://store:9000", "store:9000/bucket", "user@store"}},
		{"BLOB_BUCKET", "blob.bucket", []string{"abc", "my.bucket-1", strings.Repeat("a", 63)},
			[]string{"ab", strings.Repeat("a", 64), "My-Bucket", "my_bucket", "bucket/other", "192.168.1.1", "a..b", "-ab", " "}},
		{"NATS_URL", "nats.url",
			[]string{"nats://a:1,nats://b:2", "a:1, b", "tls://user:p%40ss@a", "ws://a:80",
				"nats://user:1%2C2@a", "user:1@a,nats://user:2@b", "nats://user:1@a,b"},
			[]string{"nats://a,", "nats://", "nats://a:port", "nats://user:12/3@a",
				"nats://user:1,2@a", "nats://1,2@a", "nats://user:1,2,3@a", "nats://user:1@a,user:2@b"}},
		{"NATS_CREDS", "nats.creds", []string{testCreds}, []string{"/etc/nats/user.creds"}},
		{"NATS_SUBJECT_PREFIX", "nats.subjectPrefix",
			[]string{"nimbus", "a.b.c", "A-1_b:c"},
			[]string{".", ".a", "a.", "a..b", "a b", " ", "a.*", "a.>", "$SYS", "a\n"}},
		{"SHUTDOWN_TIMEOUT", "shutdownTimeout", []string{"1ms", "1h"}, []string{"0", "999us", "-1s"}},
		{"DB_WORKER_COUNT", "db.workerCount", []string{"1", "4096"}, []string{"0", "4097", "-1"}},
		{"DB_WORKER_QUEUE_SIZE", "db.workerQueueSize", []string{"1", "65536"}, []string{"0", "65537", "-1"}},
		{"DB_REQUEST_TIMEOUT", "db.requestTimeout", []string{"1ms", "1h"}, []string{"0", "999us", "-1s"}},
		{"DB_LINE_READERS", "db.lineReaders", []string{"1", "256"}, []string{"0", "257", "-1"}},
		{"DB_MAX_CONCURRENT_READS", "db.maxConcurrentReads", []string{"1", "64"}, []string{"0", "65", "-1"}},
		{"DB_POINT_CACHE_MB", "db.pointCacheMb", []string{"0", "1048576"}, []string{"1048577", "-1"}},
		{"DB_MANIFEST_CACHE_MB", "db.manifestCacheMb", []string{"0", "1048576"}, []string{"1048577", "-1"}},
		{"DB_POINT_CACHE_DELAY", "db.pointCacheDelay", []string{"0", "0s", "1ns", "1h"}, []string{"-1ns", "1h0m0.000000001s", "61m"}},
	}
	for _, tt := range tests {
		load := func(t *testing.T, value string) error {
			isolate(t)
			setRequiredEnv(t)
			t.Setenv(tt.env, value)
			_, err := Load("")
			return err
		}
		for _, value := range tt.accepted {
			t.Run(tt.env+" accepts "+value, func(t *testing.T) {
				if err := load(t, value); err != nil {
					t.Error(err)
				}
			})
		}
		for _, value := range tt.rejected {
			t.Run(tt.env+" rejects "+value, func(t *testing.T) {
				requireError(t, load(t, value), tt.key)
			})
		}
	}
}

// TestLoad_UnparsableEnv checks that a value of the wrong type is reported with the
// variable and the kind of value it needs, and that the value itself is not repeated:
// a secret that ended up in the wrong variable must not reach the log.
func TestLoad_UnparsableEnv(t *testing.T) {
	const secret = "hunter2-S3cr3t"
	tests := []struct {
		name   string
		kind   string
		values []string
	}{
		{"SHARD_COUNT", "a whole number", []string{"abc", "1.5", "99999999999999999999"}},
		{"HEALTH_PORT", "a whole number", []string{"http"}},
		{"BLOB_USE_SSL", "true or false", []string{"maybe"}},
		{"SHUTDOWN_TIMEOUT", "a duration such as 1500ms", []string{"25", "soon"}},
		{"DB_WORKER_COUNT", "a whole number", []string{"many"}},
		{"DB_WORKER_QUEUE_SIZE", "a whole number", []string{"many"}},
		{"DB_REQUEST_TIMEOUT", "a duration such as 1500ms", []string{"10", "soon"}},
		{"DB_LINE_READERS", "a whole number", []string{"many"}},
		{"DB_MAX_CONCURRENT_READS", "a whole number", []string{"many"}},
		{"DB_POINT_CACHE_MB", "a whole number", []string{"1g"}},
		{"DB_MANIFEST_CACHE_MB", "a whole number", []string{"1g"}},
		{"DB_POINT_CACHE_DELAY", "a duration such as 1500ms", []string{"60", "later"}},
	}
	for _, tt := range tests {
		for _, value := range append(tt.values, secret) {
			t.Run(tt.name+"="+value, func(t *testing.T) {
				isolate(t)
				setRequiredEnv(t)
				t.Setenv(tt.name, value)
				_, err := Load("")
				requireError(t, err, "environment variable "+tt.name+" must be "+tt.kind)
				if strings.Contains(err.Error(), value) {
					t.Errorf("the error repeats the value %q: %v", value, err)
				}
			})
		}
	}
}

// TestLoad_RequiredValues checks that each value without a default is asked for.
func TestLoad_RequiredValues(t *testing.T) {
	tests := map[string]string{
		"BLOB_ENDPOINT":          "blob.endpoint is required",
		"BLOB_ACCESS_KEY_ID":     "blob.accessKeyID is required",
		"BLOB_SECRET_ACCESS_KEY": "blob.secretAccessKey is required",
		"BLOB_BUCKET":            "blob.bucket is required",
	}
	for name, message := range tests {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			setRequiredEnv(t)
			t.Setenv(name, "")
			_, err := Load("")
			requireError(t, err, message)
		})
	}
}

// TestLoad_ReportsAllProblems checks that one start shows everything that has to be fixed.
func TestLoad_ReportsAllProblems(t *testing.T) {
	isolate(t)
	t.Setenv("SHARD_COUNT", "abc")
	t.Setenv("DB_REQUEST_TIMEOUT", "10")
	t.Setenv("HEALTH_PORT", "0")
	t.Setenv("NATS_URL", "nats://good,nats://,nats://bad:port")

	_, err := Load("")
	requireError(t, err, "SHARD_COUNT", "DB_REQUEST_TIMEOUT", "healthPort", "blob.endpoint",
		"blob.accessKeyID", "blob.secretAccessKey", "blob.bucket", "entry 2", "entry 3")
}

// TestLoad_InvalidYAML checks files that must be refused.
func TestLoad_InvalidYAML(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want []string
	}{
		{"syntax error", "nats:\n\turl: x", []string{"line 2"}},
		{"unknown top-level key", "shardcount: 3", []string{"line 1", "shardcount"}},
		{"unknown nested key", "nats:\n  uri: x", []string{"line 2", "uri"}},
		{"removed db.channelBufferSize", "db:\n  channelBufferSize: 1", []string{"channelBufferSize"}},
		{"removed blob.blobOperationTimeout", "blob:\n  blobOperationTimeout: 1s", []string{"blobOperationTimeout"}},
		{"removed nats.shutdownGracePeriod", "nats:\n  shutdownGracePeriod: 1s", []string{"shutdownGracePeriod"}},
		{"duplicate key", "shardCount: 1\nshardCount: 2", []string{"shardCount"}},
		{"wrong type", "shardCount: many", []string{"line 1", "int"}},
		{"shutdown timeout without unit", "logLevel: info\nshutdownTimeout: 25", []string{"line 2", "time.Duration"}},
		{"request timeout without unit", "db:\n  requestTimeout: 10", []string{"line 2", "time.Duration"}},
		{"second document", "shardCount: 1\n---\nshardCount: 2", []string{"only one YAML document"}},
		{"second document that is broken", "shardCount: 1\n---\n{", []string{"only one YAML document"}},
		{"second document after an empty one", "---\n---\nshardCount: 2", []string{"only one YAML document"}},
		{"several problems", "a: 1\nshardCount: x\nb: 2", []string{"line 1", "line 2", "line 3"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			setRequiredEnv(t)
			path := writeFile(t, tt.yaml)
			_, err := Load(path)
			requireError(t, err, append(tt.want, path)...)
		})
	}
}

// TestLoad_DecimalsInYAML checks that a decimal number is refused and not cut down to a
// whole one, for every whole number setting.
func TestLoad_DecimalsInYAML(t *testing.T) {
	for _, content := range []string{
		"\nshardCount: 16.7",
		"\nshardCount: 16.0",
		"\nshardCount: 1.6e1",
		"\nhealthPort: 80.9",
		"db:\n  workerCount: 3.9",
		"db:\n  workerQueueSize: 3.9",
		"db:\n  requestTimeout: 1.5",
	} {
		t.Run(content, func(t *testing.T) {
			isolate(t)
			setRequiredEnv(t)
			_, err := Load(writeFile(t, content))
			requireError(t, err, "line 2", "decimal numbers are not supported")
		})
	}
	t.Run("quoted text and decimal durations are fine", func(t *testing.T) {
		isolate(t)
		setRequiredEnv(t)
		cfg, err := Load(writeFile(t, "nats: {subjectPrefix: \"1.5\"}\ndb: {requestTimeout: 1.5s}"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.NATS.SubjectPrefix != "1.5" || cfg.Db.RequestTimeout != 1500*time.Millisecond {
			t.Errorf("got %q and %s", cfg.NATS.SubjectPrefix, cfg.Db.RequestTimeout)
		}
	})
}

// TestLoad_ExplicitZeroInYAML checks that a zero in the file is refused and not replaced by the default.
func TestLoad_ExplicitZeroInYAML(t *testing.T) {
	isolate(t)
	setRequiredEnv(t)
	_, err := Load(writeFile(t, "shardCount: 0\nnats: {url: \"\", subjectPrefix: \"\"}\ndb: {requestTimeout: 0s}"))
	requireError(t, err, "shardCount", "nats.url", "nats.subjectPrefix", "db.requestTimeout")
}

// TestLoad_FileLookup checks which files must exist.
func TestLoad_FileLookup(t *testing.T) {
	t.Run("a given path must exist", func(t *testing.T) {
		isolate(t)
		setRequiredEnv(t)
		_, err := Load("missing.yml")
		requireError(t, err, "missing.yml")
	})
	t.Run("the default path must exist when it is given", func(t *testing.T) {
		isolate(t)
		setRequiredEnv(t)
		_, err := Load(DefaultConfigPath)
		requireError(t, err, DefaultConfigPath)
	})
	t.Run("the default file is used when it exists", func(t *testing.T) {
		isolate(t)
		if err := os.WriteFile(DefaultConfigPath, []byte(fullYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load("")
		if err != nil {
			t.Fatal(err)
		}
		if *cfg != fullYAMLConfig() {
			t.Errorf("the default file was not used: %+v", *cfg)
		}
	})
	t.Run("an unreadable default file is an error", func(t *testing.T) {
		isolate(t)
		setRequiredEnv(t)
		if err := os.Mkdir(DefaultConfigPath, 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := Load("")
		requireError(t, err, DefaultConfigPath)
	})
	t.Run("a file without content is valid", func(t *testing.T) {
		isolate(t)
		setRequiredEnv(t)
		cfg, err := Load(writeFile(t, "# nothing here\n"))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ShardCount != DefaultShardCount {
			t.Errorf("ShardCount = %d", cfg.ShardCount)
		}
	})
}

// TestLoad_ExampleFile checks that the example in the repository loads as it is and
// uses the ports and credentials of the compose stack.
func TestLoad_ExampleFile(t *testing.T) {
	path, err := filepath.Abs("../.config.yml")
	if err != nil {
		t.Fatal(err)
	}
	compose, err := os.ReadFile("../compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	isolate(t)

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	natsURL, err := url.Parse(cfg.NATS.URL)
	if err != nil {
		t.Fatal(err)
	}
	storageHost, storagePort, err := net.SplitHostPort(cfg.Blob.Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if storageHost != "localhost" || natsURL.Hostname() != "localhost" {
		t.Errorf("the example must point to this machine, got %s and %s", storageHost, natsURL.Hostname())
	}
	for _, want := range []string{
		":-" + natsURL.Port() + "}:4222",
		":-" + storagePort + "}:9000",
		"nats://" + natsURL.User.String() + "@",
		" " + cfg.Blob.AccessKeyID + "\n",
		" " + cfg.Blob.SecretAccessKey + "\n",
		"BLOB_BUCKET: " + cfg.Blob.Bucket + "\n",
	} {
		if !strings.Contains(string(compose), want) {
			t.Errorf("compose.yaml does not contain %q", want)
		}
	}
}

// TestLoad_ErrorsHideSecrets puts a secret in places where it breaks loading.
func TestLoad_ErrorsHideSecrets(t *testing.T) {
	files := map[string]string{
		"type mismatch":        "shardCount: s3cret",
		"value of a section":   "blob: s3cret",
		"value with backtick":  "blob: 's3cret`'",
		"value with newline":   "blob: \"\\ns3cret\"",
		"looks like an anchor": "blob:\n  secretAccessKey: *s3cret",
		"tagged value":         "blob:\n  secretAccessKey: !!int s3cret",
		"no space after colon": "blob: {accessKeyID: a, secretAccessKey:s3cret}",
		"no space, with colon": "blob: {secretAccessKey:a:s3cret not found in type s3cret}",
		"no space, twice":      "blob: {secretAccessKey:s3cret, secretAccessKey:s3cret}",
		"syntax error":         "blob:\n  secretAccessKey: s3cret: s3cret",
	}
	for name, content := range files {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			_, err := Load(writeFile(t, content))
			requireHidden(t, err)
		})
	}

	variables := map[string]string{
		"NATS_URL":      "nats://user:s3cret@host:port",
		"NATS_CREDS":    "s3cret",
		"BLOB_ENDPOINT": "http://user:s3cret@store",
		"BLOB_BUCKET":   "s3cret/with/slashes",
	}
	for name, value := range variables {
		t.Run(name, func(t *testing.T) {
			isolate(t)
			setRequiredEnv(t)
			t.Setenv(name, value)
			_, err := Load("")
			requireHidden(t, err)
		})
	}
}

// TestLoad_ErrorNamesKeyWithoutSpace checks that hiding the value keeps the key readable.
func TestLoad_ErrorNamesKeyWithoutSpace(t *testing.T) {
	isolate(t)
	_, err := Load(writeFile(t, "blob: {secretAccessKey:s3cret}"))
	requireError(t, err, "line 1: field secretAccessKey:[hidden] not found in type")
}

// TestLoad_OneDocumentWithMarkers checks that a single document may start and end with markers.
func TestLoad_OneDocumentWithMarkers(t *testing.T) {
	isolate(t)
	setRequiredEnv(t)
	cfg, err := Load(writeFile(t, "# comment\n---\nshardCount: 3\n...\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ShardCount != 3 {
		t.Errorf("ShardCount = %d, want 3", cfg.ShardCount)
	}
}

// requireHidden fails unless there is an error that does not show the secret. YAML
// errors cut values short, so a part of the secret is searched for.
func requireHidden(t *testing.T, err error) {
	t.Helper()
	requireError(t, err)
	if strings.Contains(err.Error(), "s3c") {
		t.Errorf("the error shows a secret: %v", err)
	}
}

// TestLoad_Logging checks that the configuration is logged without secrets.
func TestLoad_Logging(t *testing.T) {
	isolate(t)
	setRequiredEnv(t)
	t.Setenv("NATS_URL", "nats://user:first-password@a:1,nats://user:second-password@b:2")
	t.Setenv("NATS_CREDS", testCreds)
	output := captureLog(t)

	if _, err := Load(""); err != nil {
		t.Fatal(err)
	}
	logged := output.String()
	for _, want := range []string{
		`"shardCount":16`, `"healthPort":8080`, `"logLevel":"info"`,
		`"blob.endpoint":"store:9000"`, `"blob.bucket":"my-bucket"`, `"blob.useSSL":false`,
		`"nats.url":"nats://xxxxx@a:1,nats://xxxxx@b:2"`, `"nats.credsProvided":true`,
		`"nats.subjectPrefix":"nimbus"`, `"shutdownTimeout":"25s"`,
		`"db.workerCount":64`, `"db.workerQueueSize":16`, `"db.requestTimeout":"10s"`,
		`"db.lineReaders":16`, `"db.maxConcurrentReads":8`, `"db.pointCacheMb":256`, `"db.manifestCacheMb":64`,
		`"db.pointCacheDelay":"1m0s"`,
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("log does not contain %s", want)
		}
	}
	for _, secret := range []string{"first-password", "second-password", "creds-jwt", "blob-secret", "key-id"} {
		if strings.Contains(logged, secret) {
			t.Errorf("log contains the secret %q", secret)
		}
	}
}

// TestLoad_UnencryptedStorageWarning checks that the warning depends on blob.useSSL.
func TestLoad_UnencryptedStorageWarning(t *testing.T) {
	for useSSL, wantWarning := range map[string]bool{"false": true, "true": false} {
		t.Run("useSSL="+useSSL, func(t *testing.T) {
			isolate(t)
			setRequiredEnv(t)
			t.Setenv("BLOB_USE_SSL", useSSL)
			output := captureLog(t)
			if _, err := Load(""); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(output.String(), `"level":"warn"`); got != wantWarning {
				t.Errorf("warning logged = %t, want %t", got, wantWarning)
			}
		})
	}
}
