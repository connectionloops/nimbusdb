package configurations

import "time"

const (
	// AppName is the name of the application, as shown to humans
	AppName = "NimbusDb"

	// SystemHandlersQueueGroup is the NATS queue group shared by all nodes for system requests
	SystemHandlersQueueGroup = "common_config_qg"
)

// Log levels accepted in Config.LogLevel. Higher ones are left out because NimbusDb logs
// failures as errors: with "fatal" or "panic" a failed start would be silent.
const (
	LogLevelTrace = "trace"
	LogLevelDebug = "debug"
	LogLevelInfo  = "info"
	LogLevelWarn  = "warn"
	LogLevelError = "error"
)

// Defaults for settings that neither the YAML file nor the environment sets.
const (
	// DefaultShardCount is the default number of shards
	DefaultShardCount = 16

	// DefaultHealthPort is the default port of the health and metrics server
	DefaultHealthPort = 8080

	// DefaultLogLevel is the default logging level
	DefaultLogLevel = LogLevelInfo

	// DefaultShutdownTimeout is the default limit for the whole graceful shutdown.
	// It stays below the 30s Kubernetes waits by default before it kills a pod.
	DefaultShutdownTimeout = 25 * time.Second

	// DefaultNATSURL is the default NATS server URL
	DefaultNATSURL = "nats://localhost:4222"

	// DefaultNATSSubjectPrefix is the default subject prefix for NATS
	DefaultNATSSubjectPrefix = "nimbus"

	// DefaultDbWorkerCount is the default number of workers
	DefaultDbWorkerCount = 64

	// DefaultDbWorkerQueueSize is the default number of requests that can wait for one worker
	DefaultDbWorkerQueueSize = 16

	// DefaultDbRequestTimeout is the default time a request has from receipt to reply
	DefaultDbRequestTimeout = 10 * time.Second

	// DefaultDbLineReaders is the default number of line reads served at the same time
	DefaultDbLineReaders = 16

	// DefaultDbMaxConcurrentReads is the default number of objects one line read fetches at the same time
	DefaultDbMaxConcurrentReads = 8

	// DefaultDbPointCacheMb is the default memory for cached point objects in MiB
	DefaultDbPointCacheMb = 256

	// DefaultDbPointCacheDelay is the default time after the start in which nothing is
	// put into the point cache
	DefaultDbPointCacheDelay = time.Minute

	// DefaultDbManifestCacheMb is the default memory for the known ends of lines in MiB
	DefaultDbManifestCacheMb = 64
)

// Limits enforced when the configuration is loaded.
const (
	// MinShardCount is the minimum allowed number of shards
	MinShardCount = 1

	// MaxShardCount is the maximum allowed number of shards
	MaxShardCount = 256

	// MaxPort is the highest TCP port
	MaxPort = 65535

	// MaxDbWorkerCount is the maximum allowed number of workers
	MaxDbWorkerCount = 4096

	// MaxDbWorkerQueueSize is the maximum allowed queue size of one worker
	MaxDbWorkerQueueSize = 65536

	// MaxDbLineReaders is the maximum allowed number of line readers
	MaxDbLineReaders = 256

	// MaxDbConcurrentReads is the maximum allowed number of concurrent fetches of one line read
	MaxDbConcurrentReads = 64

	// MaxDbCacheMb is the maximum allowed size of a cache in MiB (one TiB)
	MaxDbCacheMb = 1048576

	// MaxDbPointCacheDelay is the longest allowed time without filling the point cache
	MaxDbPointCacheDelay = time.Hour

	// MinTimeout is the shortest allowed value for every timeout
	MinTimeout = time.Millisecond
)
