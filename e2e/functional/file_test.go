package functional

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// variables names the environment variable of every setting. The keys are written as in devdocs/config.md.
var variables = map[string]string{
	"shardCount":            "SHARD_COUNT",
	"healthPort":            "HEALTH_PORT",
	"logLevel":              "LOG_LEVEL",
	"shutdownTimeout":       "SHUTDOWN_TIMEOUT",
	"blob.endpoint":         "BLOB_ENDPOINT",
	"blob.bucket":           "BLOB_BUCKET",
	"blob.accessKeyID":      "BLOB_ACCESS_KEY_ID",
	"blob.secretAccessKey":  "BLOB_SECRET_ACCESS_KEY",
	"blob.useSSL":           "BLOB_USE_SSL",
	"nats.url":              "NATS_URL",
	"nats.creds":            "NATS_CREDS",
	"nats.subjectPrefix":    "NATS_SUBJECT_PREFIX",
	"db.workerCount":        "DB_WORKER_COUNT",
	"db.workerQueueSize":    "DB_WORKER_QUEUE_SIZE",
	"db.requestTimeout":     "DB_REQUEST_TIMEOUT",
	"db.lineReaders":        "DB_LINE_READERS",
	"db.maxConcurrentReads": "DB_MAX_CONCURRENT_READS",
	"db.pointCacheMb":       "DB_POINT_CACHE_MB",
	"db.pointCacheDelay":    "DB_POINT_CACHE_DELAY",
	"db.manifestCacheMb":    "DB_MANIFEST_CACHE_MB",
}

// settings holds values by key.
type settings map[string]string

// workingSettings returns a value for every key, with which a server starts in a calm lab.
func workingSettings(prefix string, port int, endpoint, bucket string) settings {
	accessKey, secretKey := harness.StorageLogin()
	return settings{
		"shardCount": "3", "healthPort": strconv.Itoa(port), "logLevel": "debug", "shutdownTimeout": "1s",
		"blob.endpoint": endpoint, "blob.bucket": bucket, "blob.accessKeyID": accessKey, "blob.secretAccessKey": secretKey, "blob.useSSL": "false",
		"nats.url": "nats://nats:4222", "nats.creds": "", "nats.subjectPrefix": prefix,
		"db.workerCount": "2", "db.workerQueueSize": "3", "db.requestTimeout": "3s",
		"db.lineReaders": "1", "db.maxConcurrentReads": "2", "db.pointCacheMb": "0", "db.pointCacheDelay": "0s", "db.manifestCacheMb": "0",
	}
}

// with returns a copy in which one value is different. The key may be a new one.
func (s settings) with(key, value string) settings {
	changed := maps.Clone(s)
	changed[key] = value
	return changed
}

// yaml writes a configuration file, one setting per line and the sections last.
func (s settings) yaml() string {
	var top, sections strings.Builder
	last := ""
	for _, key := range slices.Sorted(maps.Keys(s)) {
		value := s[key]
		if value == "" {
			value = `""`
		}
		section, name, nested := strings.Cut(key, ".")
		if !nested {
			fmt.Fprintf(&top, "%s: %s\n", key, value)
			continue
		}
		if section != last {
			fmt.Fprintf(&sections, "%s:\n", section)
			last = section
		}
		fmt.Fprintf(&sections, "  %s: %s\n", name, value)
	}
	return top.String() + sections.String()
}

// variables writes the same settings as environment variables.
func (s settings) variables() harness.Env {
	env := harness.Env{}
	for key, value := range s {
		env[variables[key]] = value
	}
	return env
}

// noVariables removes the variables that the harness normally sets, so that a file alone decides.
func noVariables() harness.Env {
	env := harness.Env{}
	for _, name := range variables {
		env[name] = ""
	}
	return env
}

// fileServer is a running server whose container holds many configuration files, for other processes to try.
type fileServer struct {
	*harness.Server
	// lab is where it runs, and bucket exists there, for all files.
	lab    *harness.Lab
	bucket string
	// files holds the content by name, until the server starts.
	files map[string]string
}

// newFileServer prepares the server. It starts later, when it has its files.
func newFileServer(t *testing.T) *fileServer {
	t.Helper()
	lab := harness.CalmLab(t)
	return &fileServer{lab: lab, bucket: lab.NewBucket(), files: map[string]string{}}
}

// add stores a file and returns the arguments that make a server read it.
func (f *fileServer) add(content string) []string {
	name := fmt.Sprintf("file-%c%c.yml", 'a'+len(f.files)/26, 'a'+len(f.files)%26)
	f.files[name] = content
	return []string{"-config", harness.FileDirectory + "/" + name}
}

// next returns working settings with a port and a prefix that no other file has, so that nothing but a deliberate change
// can make them fail.
func (f *fileServer) next() settings {
	return workingSettings(fmt.Sprintf("from-file-%d", len(f.files)), 30000+len(f.files), "storage:9000", f.bucket)
}

// start launches the server that holds the files. It does not use them itself.
func (f *fileServer) start(t *testing.T) {
	t.Helper()
	f.Server = f.lab.Launch(harness.Launch{Files: f.files})
	f.WaitUntilReady()
}

// wrongValues has a value for every key with which no server can start, because it breaks a rule or does not work in the
// lab.
var wrongValues = settings{
	"shardCount": "257", "healthPort": "65536", "logLevel": "loud", "shutdownTimeout": "0s",
	"blob.endpoint": "http://storage:9000", "blob.bucket": "no-such-bucket", "blob.accessKeyID": "nobody", "blob.secretAccessKey": "wrong-secret",
	"blob.useSSL": "maybe",
	"nats.url":    "nats://nats:1", "nats.creds": "/run/secrets/nimbusdb.creds", "nats.subjectPrefix": "a..b",
	"db.workerCount": "4097", "db.workerQueueSize": "65537", "db.requestTimeout": "0s",
	"db.lineReaders": "257", "db.maxConcurrentReads": "65", "db.pointCacheMb": "1048577", "db.pointCacheDelay": "61m",
	"db.manifestCacheMb": "1048577",
}

// TestEveryKeyIsReadFromFileAndVariable takes settings that work and spoils one at a time. In the file that must stop the
// server, which proves that it reads the key. In a variable next to the working file it must do so as well, which proves
// that the variable wins.
func TestEveryKeyIsReadFromFileAndVariable(t *testing.T) {
	t.Parallel()
	server := newFileServer(t)
	working := server.add(server.next().yaml())
	spoiled := map[string][]string{}
	for key := range variables {
		spoiled[key] = server.add(server.next().with(key, wrongValues[key]).yaml())
	}
	server.start(t)

	for key, variable := range variables {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			server.Refuses(t, harness.Launch{Env: noVariables(), Args: spoiled[key]})
		})
		t.Run(variable, func(t *testing.T) {
			t.Parallel()
			env := noVariables()
			env[variable] = wrongValues[key]
			server.Refuses(t, harness.Launch{Env: env, Args: working})
		})
	}
}

// TestMistakesInTheFileAreErrors covers what is wrong with a file apart from the values.
func TestMistakesInTheFileAreErrors(t *testing.T) {
	t.Parallel()
	server := newFileServer(t)
	mistakes := map[string][]string{
		"unknown key":           server.add(server.next().with("shardCuont", "3").yaml()),
		"unknown nested key":    server.add(server.next().with("db.channelBufferSize", "256").yaml()),
		"removed key":           server.add(server.next().with("blob.deleteMarkerCleanupDelayDays", "3").yaml()),
		"second removed key":    server.add(server.next().with("blob.nonCurrentVersionCleanupDelayDays", "3").yaml()),
		"unknown section":       server.add(server.next().with("cache.size", "256").yaml()),
		"key in other case":     server.add(server.next().with("ShardCount", "3").yaml()),
		"broken YAML":           server.add(server.next().yaml() + "broken: [\n"),
		"duration without unit": server.add(server.next().with("db.requestTimeout", "10").yaml()),
		"decimal":               server.add(server.next().with("shardCount", "3.7").yaml()),
		"decimal without need":  server.add(server.next().with("shardCount", "3.0").yaml()),
		"second document":       server.add(server.next().yaml() + "---\nshardCount: 4\n"),
		"missing file":          {"-config", harness.FileDirectory + "/no-such-file.yml"},
	}
	server.start(t)
	for title, arguments := range mistakes {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			server.Refuses(t, harness.Launch{Env: noVariables(), Args: arguments})
		})
	}
}

// TestWhereTheFileIsFound covers the default file in the working directory and both spellings of the argument.
func TestWhereTheFileIsFound(t *testing.T) {
	t.Parallel()
	server := newFileServer(t)
	inDirectory, named := server.next(), []string(nil)
	inDirectory["shardCount"] = "4"
	server.add(inDirectory.yaml())
	server.files[".config.yml"] = inDirectory.yaml()
	named = server.add(server.next().yaml())
	server.start(t)

	for title, test := range map[string]struct {
		// arguments and directory tell the server where to look.
		arguments []string
		directory string
		// shards is the shard count of the file that it must find.
		shards int
	}{
		"working directory":    {nil, harness.FileDirectory, 4},
		"no file":              {nil, "/", 16},
		"--config":             {[]string{"--config", named[1]}, "/", 3},
		"-c":                   {[]string{"-c", named[1]}, "/", 3},
		"argument comes first": {[]string{"-config", named[1]}, harness.FileDirectory, 3},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			db := server.Accepts(t, harness.Launch{Args: test.arguments, WorkDir: test.directory})
			if db.Shards != test.shards {
				t.Errorf("the server has %d shards, want %d", db.Shards, test.shards)
			}
		})
	}
}

// TestEverySettingHasAnEffect measures what a server does with its settings, once from a file alone and once from
// variables next to a file in which everything is different.
func TestEverySettingHasAnEffect(t *testing.T) {
	t.Parallel()
	// All of these are valid, so only their effect can show that the server uses them.
	other := settings{
		"shardCount": "5", "healthPort": "9292", "logLevel": "error", "shutdownTimeout": "3m",
		"blob.endpoint": "storage:1", "blob.bucket": "other-bucket", "blob.accessKeyID": "nobody", "blob.secretAccessKey": "wrong-secret", "blob.useSSL": "true",
		"nats.url": "nats://nats:1", "nats.creds": "", "nats.subjectPrefix": "other.prefix",
		"db.workerCount": "7", "db.workerQueueSize": "9", "db.requestTimeout": "2m",
		"db.lineReaders": "6", "db.maxConcurrentReads": "9", "db.pointCacheMb": "100", "db.pointCacheDelay": "2m", "db.manifestCacheMb": "100",
	}
	t.Run("file", func(t *testing.T) {
		t.Parallel()
		followsSettings(t, "from.file", func(wanted settings) (string, harness.Env) { return wanted.yaml(), noVariables() })
	})
	t.Run("variables", func(t *testing.T) {
		t.Parallel()
		followsSettings(t, "from.variables", func(wanted settings) (string, harness.Env) { return other.yaml(), wanted.variables() })
	})
}

// followsSettings starts servers with settings that are not the defaults and checks each effect that shows from outside.
// The function configure turns the settings into a file and variables.
func followsSettings(t *testing.T, prefix string, configure func(settings) (string, harness.Env)) {
	t.Helper()
	const port, requestTimeout = 9191, 3 * time.Second
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	bucket := lab.NewBucket()
	wanted := workingSettings(prefix, port, lab.StorageAddress(), bucket)
	launch := func(wanted settings) *harness.Server {
		file, env := configure(wanted)
		server := lab.Launch(harness.Launch{
			Files: map[string]string{"settings.yml": file}, Args: []string{"--config", harness.FileDirectory + "/settings.yml"},
			Env: env, HTTPPort: port,
		}).WithSettings(prefix, bucket)
		server.WaitUntilReady()
		return server
	}

	// That it is ready proves the addresses, the keys and the HTTP port, and that it answers proves the prefix.
	server := launch(wanted)
	db := server.Connect()
	if db.Shards != 3 {
		t.Errorf("the server has %d shards, want 3", db.Shards)
	}
	db.Write("f", []byte("x")).IsAcknowledged()
	db.Storage.Holds(harness.Point("f"), []byte("x"))
	waitForQueues(t, db, 0, 0)
	gate.Close()
	audit := load.NewAudit(t, db.Conn, 100)
	for i := range 100 {
		audit.MustSubmit(t, db.ReadRequest(fmt.Sprint(i)), nil)
	}
	// Two workers, and three waiting requests for each.
	waitForQueues(t, db, 2, 6)
	result := audit.Finish(requestTimeout + 20*time.Second)
	result.EveryRequestAnsweredOnce(t)
	if slowest := result.Latencies[harness.Busy].Percentile(100); slowest < requestTimeout-time.Second || slowest > 3*requestTimeout {
		t.Errorf("a stuck request was answered after %v, want about %v", slowest, requestTimeout)
	}
	server.Kill()

	// A second server shows its shutdownTimeout of 1s. Its requests never expire by themselves, so it does not matter how
	// long the container engine takes to deliver the signal.
	gate.Open()
	server = launch(wanted.with("db.requestTimeout", "5m"))
	db = server.Connect()
	followsLineSettings(t, gate, db)
	holdOneRequest(t, gate, db, 0)
	server.Terminate()
	if code := server.ExitCode(15 * time.Second); code != 1 {
		t.Errorf("exit code %d, want 1 soon after the shutdownTimeout of 1s", code)
	}
}

// followsLineSettings measures that both caches are off, and one line reader with two files at a time. The requests of the
// server must not expire.
func followsLineSettings(t *testing.T, gate *harness.Gate, db *harness.DB) {
	t.Helper()
	line := harness.NumberedObjects(1, 10)
	db.Storage.PutLine("line", 1, line...)
	gate.Forget()
	for range 2 {
		db.Read("f").Returns([]byte("x"))
		db.LineRead("line").Holds(line...)
	}
	if points, manifests := gate.Arrived("GET", harness.Point("f")), gate.Arrived("GET", harness.Manifest("line")); points != 2 || manifests != 2 {
		t.Errorf("without caches two reads led to %d requests for the object and %d for the manifest, want 2 and 2", points, manifests)
	}

	fillLineReaders(t, gate, db, 1, 2)()
}

// secretInTheWrongPlace is a value that must never be printed.
const secretInTheWrongPlace = "zq7marker"

// TestTypeErrorsNameThePlaceAndHideTheValue puts a secret where a number, a duration or a boolean belongs. The error on
// the terminal or in the log must say where it is, but not what it is.
func TestTypeErrorsNameThePlaceAndHideTheValue(t *testing.T) {
	t.Parallel()
	typed := []string{
		"shardCount", "healthPort", "shutdownTimeout", "blob.useSSL", "db.workerCount", "db.workerQueueSize",
		"db.requestTimeout", "db.lineReaders", "db.maxConcurrentReads", "db.pointCacheMb",
		"db.pointCacheDelay", "db.manifestCacheMb",
	}
	// So many comments give the settings line numbers that no time stamp contains.
	const comments = 700
	server := newFileServer(t)
	type mistake struct {
		// arguments make the server read the file.
		arguments []string
		// line is where the wrong value is.
		line int
	}
	inFile := map[string]mistake{}
	addFile := func(key, value string) {
		content := strings.Repeat("# comment\n", comments) + server.next().with(key, value).yaml()
		before, _, _ := strings.Cut(content, value)
		inFile[key] = mistake{arguments: server.add(content), line: strings.Count(before, "\n") + 1}
	}
	for _, key := range typed {
		addFile(key, secretInTheWrongPlace)
	}
	// A list where a text belongs.
	addFile("blob.secretAccessKey", "["+secretInTheWrongPlace+"]")
	server.start(t)

	refusal := func(t *testing.T, launch harness.Launch) string {
		t.Helper()
		ended := server.RunToEnd(t, launch)
		if ended.Code != 1 {
			t.Errorf("exit code %d, want 1", ended.Code)
		}
		if strings.Contains(ended.Output(), secretInTheWrongPlace) {
			t.Errorf("the error repeats the value: %s", ended.Output())
		}
		return ended.Stderr
	}
	for _, key := range typed {
		variable := variables[key]
		t.Run(variable, func(t *testing.T) {
			t.Parallel()
			if output := refusal(t, harness.Launch{Env: harness.Env{variable: secretInTheWrongPlace}}); !strings.Contains(output, variable) {
				t.Errorf("the error does not name %s: %s", variable, output)
			}
		})
	}
	for key, mistake := range inFile {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			output := refusal(t, harness.Launch{Env: noVariables(), Args: mistake.arguments})
			if !regexp.MustCompile(fmt.Sprintf(`\b%d\b`, mistake.line)).MatchString(output) {
				t.Errorf("the error does not name line %d: %s", mistake.line, output)
			}
		})
	}
	t.Run("all variables together", func(t *testing.T) {
		t.Parallel()
		output := refusal(t, harness.Launch{Env: harness.Env{
			"SHARD_COUNT": secretInTheWrongPlace, "BLOB_USE_SSL": secretInTheWrongPlace, "DB_WORKER_QUEUE_SIZE": "0", "BLOB_ENDPOINT": "",
		}})
		// The last two are of the right type, so the error may name the variable or the key.
		for _, name := range []string{"SHARD_COUNT", "BLOB_USE_SSL", "DB_WORKER_QUEUE_SIZE|workerQueueSize", "BLOB_ENDPOINT|endpoint"} {
			if !regexp.MustCompile(name).MatchString(output) {
				t.Errorf("the error does not mention %s: %s", name, output)
			}
		}
	})
	t.Run("file before variables", func(t *testing.T) {
		t.Parallel()
		broken := inFile["shardCount"]
		output := refusal(t, harness.Launch{Env: harness.Env{"DB_WORKER_COUNT": secretInTheWrongPlace}, Args: broken.arguments})
		inTheFile := regexp.MustCompile(fmt.Sprintf(`\b%d\b`, broken.line)).FindStringIndex(output)
		variable := strings.Index(output, "DB_WORKER_COUNT")
		if inTheFile == nil || (variable >= 0 && variable < inTheFile[0]) {
			t.Errorf("the problem in the file must be reported first: %s", output)
		}
	})
}
