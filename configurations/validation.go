package configurations

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/minio/minio-go/v7/pkg/s3utils"
)

// subjectPrefixPattern matches dot-separated tokens, none of them empty. Wildcards,
// spaces and "$" are left out: they are invalid or reserved in NATS subjects.
var subjectPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9_:-]+(\.[A-Za-z0-9_:-]+)*$`)

// validate checks every value and reports all problems at once. Messages name the
// YAML key and never contain secrets.
func validate(cfg *Config) error {
	_, logLevelError := parseLogLevel(cfg.LogLevel)
	// Checked here because errors from the NATS library repeat the URL with its password.
	_, natsURLError := parseNATSURLs(cfg.NATS.URL)

	return errors.Join(
		checkRange("shardCount", cfg.ShardCount, MinShardCount, MaxShardCount),
		checkRange("healthPort", cfg.HealthPort, 1, MaxPort),
		logLevelError,
		checkTimeout("shutdownTimeout", cfg.ShutdownTimeout),

		checkBlobEndpoint(cfg.Blob.Endpoint),
		checkRequired("blob.accessKeyID", cfg.Blob.AccessKeyID),
		checkRequired("blob.secretAccessKey", cfg.Blob.SecretAccessKey),
		checkBucket(cfg.Blob.Bucket),

		natsURLError,
		checkNATSCreds(cfg.NATS.Creds),
		checkSubjectPrefix(cfg.NATS.SubjectPrefix),

		checkRange("db.workerCount", cfg.Db.WorkerCount, 1, MaxDbWorkerCount),
		checkRange("db.workerQueueSize", cfg.Db.WorkerQueueSize, 1, MaxDbWorkerQueueSize),
		checkTimeout("db.requestTimeout", cfg.Db.RequestTimeout),
		checkRange("db.lineReaders", cfg.Db.LineReaders, 1, MaxDbLineReaders),
		checkRange("db.maxConcurrentReads", cfg.Db.MaxConcurrentReads, 1, MaxDbConcurrentReads),
		checkRange("db.pointCacheMb", cfg.Db.PointCacheMb, 0, MaxDbCacheMb),
		checkDelay("db.pointCacheDelay", cfg.Db.PointCacheDelay, MaxDbPointCacheDelay),
		checkRange("db.manifestCacheMb", cfg.Db.ManifestCacheMb, 0, MaxDbCacheMb),
	)
}

// checkRange reports a value outside lowest..highest (both allowed).
func checkRange(key string, value, lowest, highest int) error {
	if value < lowest || value > highest {
		return fmt.Errorf("%s must be between %d and %d, got %d", key, lowest, highest, value)
	}
	return nil
}

// checkRequired reports a missing value.
func checkRequired(key, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", key)
	}
	return nil
}

// checkTimeout reports a timeout below MinTimeout.
func checkTimeout(key string, value time.Duration) error {
	if value < MinTimeout {
		return fmt.Errorf("%s must be at least %s, got %s", key, MinTimeout, value)
	}
	return nil
}

// checkDelay reports a waiting time that is negative or longer than longest.
// Unlike a timeout it may be zero: no waiting at all.
func checkDelay(key string, value, longest time.Duration) error {
	if value < 0 || value > longest {
		return fmt.Errorf("%s must be between 0s and %s, got %s", key, longest, value)
	}
	return nil
}

// checkBlobEndpoint reports a missing endpoint or one that is a URL. The value is not
// repeated in the error because a URL can contain a password.
func checkBlobEndpoint(endpoint string) error {
	if strings.ContainsAny(endpoint, "/@") {
		return errors.New("blob.endpoint must be host or host:port, without scheme, user or path")
	}
	return checkRequired("blob.endpoint", endpoint)
}

// checkBucket reports a missing bucket name or one that breaks the strict S3 rules. The
// value is not repeated in the error because a value in the wrong place can be a secret.
func checkBucket(name string) error {
	if name != "" && s3utils.CheckValidBucketNameStrict(name) != nil {
		return errors.New("blob.bucket must be a valid S3 bucket name: 3 to 63 lowercase letters, digits, dots and hyphens, " +
			"with a letter or digit at both ends, without '..', '.-' or '-.', and not an IP address")
	}
	return checkRequired("blob.bucket", name)
}

// checkNATSCreds reports credentials that are not the content of a creds file.
func checkNATSCreds(creds string) error {
	if creds != "" && !strings.Contains(creds, "BEGIN NATS USER JWT") {
		return errors.New("nats.creds must be the content of a creds file, not a path")
	}
	return nil
}

// checkSubjectPrefix reports a prefix that cannot start a NATS subject.
func checkSubjectPrefix(prefix string) error {
	if !subjectPrefixPattern.MatchString(prefix) {
		return fmt.Errorf("nats.subjectPrefix %q must be tokens separated by single dots, "+
			"made of letters, digits, underscores, dashes and colons", prefix)
	}
	return nil
}
