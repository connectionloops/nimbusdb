package configurations

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"
)

// yamlValuePattern matches the places where an error of the YAML library can repeat a value
// from the file: an anchor name, a quoted value, or a key. A key contains a value when the
// space after the colon is missing, as in {secretAccessKey:hunter2}.
var yamlValuePattern = regexp.MustCompile("(?s)(anchor )'.*'|`.*`|" +
	`((?:field |mapping key ")[^:]*:).*( not found in type|" already defined)`)

// Load builds the configuration: defaults first, then the YAML file, then environment variables.
// It validates the result and logs it without secrets. Invalid environment variables and
// invalid values are reported together. Errors never contain secrets.
//
// params:
//   - path: The path to the YAML configuration file, which must exist. If empty,
//     DefaultConfigPath is used if that file exists.
//
// return:
//   - *Config: The loaded configuration struct.
//   - error: An error if the configuration could not be loaded or is invalid.
func Load(path string) (*Config, error) {
	cfg := defaultConfig()
	if err := applyFile(cfg, path); err != nil {
		return nil, err
	}
	if err := errors.Join(applyEnv(cfg), validate(cfg)); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	logConfig(cfg)
	return cfg, nil
}

// defaultConfig returns a configuration with every default filled in.
func defaultConfig() *Config {
	return &Config{
		ShardCount:      DefaultShardCount,
		HealthPort:      DefaultHealthPort,
		LogLevel:        DefaultLogLevel,
		ShutdownTimeout: DefaultShutdownTimeout,
		NATS: NATSConfig{
			URL:           DefaultNATSURL,
			SubjectPrefix: DefaultNATSSubjectPrefix,
		},
		Db: DbConfig{
			WorkerCount:        DefaultDbWorkerCount,
			WorkerQueueSize:    DefaultDbWorkerQueueSize,
			RequestTimeout:     DefaultDbRequestTimeout,
			LineReaders:        DefaultDbLineReaders,
			MaxConcurrentReads: DefaultDbMaxConcurrentReads,
			PointCacheMb:       DefaultDbPointCacheMb,
			PointCacheDelay:    DefaultDbPointCacheDelay,
			ManifestCacheMb:    DefaultDbManifestCacheMb,
		},
	}
}

// applyFile overrides cfg with the values in the YAML file. An empty path means the
// default file, which is allowed to be missing. Keys that Config does not know are errors.
func applyFile(cfg *Config, path string) error {
	optional := path == ""
	if optional {
		path = DefaultConfigPath
	}

	content, err := os.ReadFile(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to read configuration file: %w", err)
	}

	if err := decodeYAML(content, cfg); err != nil {
		return fmt.Errorf("invalid configuration file %s: %s", path, describeYAMLError(err))
	}
	return nil
}

// decodeYAML overrides cfg with the values in content, which can be empty. Its errors can
// contain values from the file, see describeYAMLError.
func decodeYAML(content []byte, cfg *Config) error {
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return err
	}
	if err := rejectDecimals(&document); err != nil {
		return err
	}

	decoder := yaml.NewDecoder(bytes.NewReader(content))
	decoder.KnownFields(true)
	if err := decoder.Decode(cfg); err != nil && !errors.Is(err, io.EOF) { // io.EOF means no content
		return err
	}
	// The decoder reads one document per call and would silently ignore the rest of the file.
	if err := decoder.Decode(&yaml.Node{}); !errors.Is(err, io.EOF) {
		return errors.New("only one YAML document is allowed, but there is more after a second \"---\"")
	}
	return nil
}

// rejectDecimals reports the first decimal number in a YAML document. No setting is one,
// and the YAML library would silently cut 16.7 down to 16 for a whole number.
func rejectDecimals(node *yaml.Node) error {
	if node.ShortTag() == "!!float" {
		return fmt.Errorf("line %d: decimal numbers are not supported: use a whole number, "+
			"a duration such as 1500ms, or quotes for text", node.Line)
	}
	for _, child := range node.Content {
		if err := rejectDecimals(child); err != nil {
			return err
		}
	}
	return nil
}

// describeYAMLError returns the text of a YAML error without the values it quotes,
// because a misplaced value can be a secret.
func describeYAMLError(err error) string {
	problems := []string{err.Error()}
	var typeError *yaml.TypeError
	if errors.As(err, &typeError) {
		problems = typeError.Errors
	}
	for i, problem := range problems {
		problems[i] = yamlValuePattern.ReplaceAllString(problem, "${1}${2}[hidden]${3}")
	}
	return strings.Join(problems, "; ")
}

// applyEnv overrides cfg with the environment variables that are set. Variables that
// are not listed here are ignored.
func applyEnv(cfg *Config) error {
	return errors.Join(
		override(&cfg.ShardCount, "SHARD_COUNT", wholeNumber, strconv.Atoi),
		override(&cfg.HealthPort, "HEALTH_PORT", wholeNumber, strconv.Atoi),
		override(&cfg.LogLevel, "LOG_LEVEL", text, asString),
		override(&cfg.ShutdownTimeout, "SHUTDOWN_TIMEOUT", duration, time.ParseDuration),

		override(&cfg.Blob.Endpoint, "BLOB_ENDPOINT", text, asString),
		override(&cfg.Blob.AccessKeyID, "BLOB_ACCESS_KEY_ID", text, asString),
		override(&cfg.Blob.SecretAccessKey, "BLOB_SECRET_ACCESS_KEY", text, asString),
		override(&cfg.Blob.Bucket, "BLOB_BUCKET", text, asString),
		override(&cfg.Blob.UseSSL, "BLOB_USE_SSL", boolean, strconv.ParseBool),

		override(&cfg.NATS.URL, "NATS_URL", text, asString),
		override(&cfg.NATS.Creds, "NATS_CREDS", text, asString),
		override(&cfg.NATS.SubjectPrefix, "NATS_SUBJECT_PREFIX", text, asString),

		override(&cfg.Db.WorkerCount, "DB_WORKER_COUNT", wholeNumber, strconv.Atoi),
		override(&cfg.Db.WorkerQueueSize, "DB_WORKER_QUEUE_SIZE", wholeNumber, strconv.Atoi),
		override(&cfg.Db.RequestTimeout, "DB_REQUEST_TIMEOUT", duration, time.ParseDuration),
		override(&cfg.Db.LineReaders, "DB_LINE_READERS", wholeNumber, strconv.Atoi),
		override(&cfg.Db.MaxConcurrentReads, "DB_MAX_CONCURRENT_READS", wholeNumber, strconv.Atoi),
		override(&cfg.Db.PointCacheMb, "DB_POINT_CACHE_MB", wholeNumber, strconv.Atoi),
		override(&cfg.Db.PointCacheDelay, "DB_POINT_CACHE_DELAY", duration, time.ParseDuration),
		override(&cfg.Db.ManifestCacheMb, "DB_MANIFEST_CACHE_MB", wholeNumber, strconv.Atoi),
	)
}

// The kinds of values of environment variables, as override names them in its errors.
const (
	wholeNumber = "a whole number"
	boolean     = "true or false"
	duration    = "a duration such as 1500ms"
	text        = "text"
)

// override sets target to the parsed value of the environment variable called name.
// An empty variable counts as unset. On a parse error target keeps its value.
// The error names the variable and the kind of value it needs, but not the value and
// not the error of the parser, which repeats the value: a value in the wrong variable
// can be a secret.
//
// params:
//   - target: Where the parsed value goes
//   - name: The name of the environment variable
//   - kind: What the value must be, for the error text
//   - parse: Turns the text of the variable into a value
//
// return:
//   - error: An error if the variable is set and cannot be parsed
func override[T any](target *T, name, kind string, parse func(string) (T, error)) error {
	value := os.Getenv(name)
	if value == "" {
		return nil
	}
	parsed, err := parse(value)
	if err != nil {
		return fmt.Errorf("environment variable %s must be %s", name, kind)
	}
	*target = parsed
	return nil
}

// asString is the parse function for environment variables that are used as they are.
func asString(text string) (string, error) {
	return text, nil
}

// logConfig logs the configuration. Credentials are left out on purpose.
func logConfig(cfg *Config) {
	log.Info().
		Int("shardCount", cfg.ShardCount).
		Int("healthPort", cfg.HealthPort).
		Str("logLevel", cfg.LogLevel).
		Str("shutdownTimeout", cfg.ShutdownTimeout.String()).
		Str("blob.endpoint", cfg.Blob.Endpoint).
		Str("blob.bucket", cfg.Blob.Bucket).
		Bool("blob.useSSL", cfg.Blob.UseSSL).
		Str("nats.url", RedactNATSURL(cfg.NATS.URL)).
		Bool("nats.credsProvided", cfg.NATS.Creds != "").
		Str("nats.subjectPrefix", cfg.NATS.SubjectPrefix).
		Int("db.workerCount", cfg.Db.WorkerCount).
		Int("db.workerQueueSize", cfg.Db.WorkerQueueSize).
		Str("db.requestTimeout", cfg.Db.RequestTimeout.String()).
		Int("db.lineReaders", cfg.Db.LineReaders).
		Int("db.maxConcurrentReads", cfg.Db.MaxConcurrentReads).
		Int("db.pointCacheMb", cfg.Db.PointCacheMb).
		Str("db.pointCacheDelay", cfg.Db.PointCacheDelay.String()).
		Int("db.manifestCacheMb", cfg.Db.ManifestCacheMb).
		Msg("Configuration loaded")

	if !cfg.Blob.UseSSL {
		log.Warn().Msg("blob.useSSL is false: data and requests travel to the object store unencrypted")
	}
}
