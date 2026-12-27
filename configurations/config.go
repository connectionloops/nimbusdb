// Package configurations loads and validates the settings of a NimbusDb node: the
// configuration file, environment variables, command-line arguments and logging.
package configurations

import "time"

// Config holds the configuration for NimbusDb, loaded from a YAML file and
// environment variables. Environment variables take precedence over the file.
// These values are common to all nodes in a NimbusDb cluster.
type Config struct {
	// ShardCount is the total number of shards in the cluster.
	// Must be between MinShardCount and MaxShardCount. Env: SHARD_COUNT.
	ShardCount int `yaml:"shardCount"`

	// HealthPort is the port of the HTTP server for health, readiness and metrics.
	// Must be between 1 and 65535. Env: HEALTH_PORT.
	HealthPort int `yaml:"healthPort"`

	// LogLevel is one of trace, debug, info, warn or error (case-insensitive). Env: LOG_LEVEL.
	LogLevel string `yaml:"logLevel"`

	// ShutdownTimeout limits the whole graceful shutdown.
	// Must be at least MinTimeout. Env: SHUTDOWN_TIMEOUT.
	ShutdownTimeout time.Duration `yaml:"shutdownTimeout"`

	// Blob configures the object store.
	Blob BlobConfig `yaml:"blob"`

	// NATS configures the messaging connection.
	NATS NATSConfig `yaml:"nats"`

	// Db configures how requests are processed.
	Db DbConfig `yaml:"db"`
}

// NATSConfig holds the configuration for NATS.
type NATSConfig struct {
	// URL is the server URL, or a comma-separated list of them. It can contain
	// passwords, so pass it through RedactNATSURL before logging it. Env: NATS_URL.
	URL string `yaml:"url"`

	// Creds is the content of a NATS creds file, not a path to one.
	// Empty means connecting without credentials. Env: NATS_CREDS.
	Creds string `yaml:"creds"`

	// SubjectPrefix is the start of every subject NimbusDb listens on. It may have
	// several dot-separated tokens, none of them empty. Env: NATS_SUBJECT_PREFIX.
	SubjectPrefix string `yaml:"subjectPrefix"`
}

// BlobConfig holds the configuration for the S3 compatible object store.
type BlobConfig struct {
	// Endpoint is the host and optional port, without a scheme. Required. Env: BLOB_ENDPOINT.
	Endpoint string `yaml:"endpoint"`

	// AccessKeyID is the access key. Required. Env: BLOB_ACCESS_KEY_ID.
	AccessKeyID string `yaml:"accessKeyID"`

	// SecretAccessKey is the secret key. Required, never logged. Env: BLOB_SECRET_ACCESS_KEY.
	SecretAccessKey string `yaml:"secretAccessKey"`

	// Bucket is the name of the bucket that holds all data of this deployment. It must
	// exist. Required. Env: BLOB_BUCKET.
	Bucket string `yaml:"bucket"`

	// UseSSL selects https for the object store connection. Env: BLOB_USE_SSL.
	UseSSL bool `yaml:"useSSL"`
}

// DbConfig holds the configuration for request processing.
type DbConfig struct {
	// WorkerCount is the number of workers, and so the maximum number of concurrent
	// storage operations. Must be between 1 and MaxDbWorkerCount. Env: DB_WORKER_COUNT.
	WorkerCount int `yaml:"workerCount"`

	// WorkerQueueSize is how many requests can wait for each worker before new ones are
	// refused as busy. Must be between 1 and MaxDbWorkerQueueSize. Env: DB_WORKER_QUEUE_SIZE.
	WorkerQueueSize int `yaml:"workerQueueSize"`

	// RequestTimeout is the time a request has from receipt to reply, including the wait
	// in the queue. Must be at least MinTimeout. Env: DB_REQUEST_TIMEOUT.
	RequestTimeout time.Duration `yaml:"requestTimeout"`

	// LineReaders is the number of line reads that can be served at the same time, and
	// as many more can wait. Must be between 1 and MaxDbLineReaders. Env: DB_LINE_READERS.
	LineReaders int `yaml:"lineReaders"`

	// MaxConcurrentReads is how many objects one line read fetches from the object store
	// at the same time. Must be between 1 and MaxDbConcurrentReads. Env: DB_MAX_CONCURRENT_READS.
	MaxConcurrentReads int `yaml:"maxConcurrentReads"`

	// PointCacheMb is the memory for cached point objects in MiB, 0 switches the cache
	// off. Must be between 0 and MaxDbCacheMb. Env: DB_POINT_CACHE_MB.
	PointCacheMb int `yaml:"pointCacheMb"`

	// PointCacheDelay is how long after its start the server puts nothing into the point
	// cache. A write that an earlier process sent may still arrive during that time, and
	// this process does not know which keys that concerns. 0 fills the cache at once.
	// Must be between 0 and MaxDbPointCacheDelay. Env: DB_POINT_CACHE_DELAY.
	PointCacheDelay time.Duration `yaml:"pointCacheDelay"`

	// ManifestCacheMb is the memory for what is known about the ends of lines in MiB,
	// 0 switches the cache off. Must be between 0 and MaxDbCacheMb. Env: DB_MANIFEST_CACHE_MB.
	ManifestCacheMb int `yaml:"manifestCacheMb"`
}
