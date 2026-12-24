package configurations

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// subjectPrefixPattern matches dot-separated tokens, none of them empty. Wildcards,
// spaces and "$" are left out: they are invalid or reserved in NATS subjects.
var subjectPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9_:-]+(\.[A-Za-z0-9_:-]+)*$`)

// validate checks every value and reports all problems at once. Messages name the
// YAML key and never contain secrets.
func validate(cfg *Config) error {
	_, logLevelError := parseLogLevel(cfg.LogLevel)

	return errors.Join(
		checkRange("shardCount", cfg.ShardCount, MinShardCount, MaxShardCount),
		checkRange("healthPort", cfg.HealthPort, 1, MaxPort),
		logLevelError,

		checkBlobEndpoint(cfg.Blob.Endpoint),
		checkRequired("blob.accessKeyID", cfg.Blob.AccessKeyID),
		checkRequired("blob.secretAccessKey", cfg.Blob.SecretAccessKey),
		checkRange("blob.deleteMarkerCleanupDelayDays", cfg.Blob.DeleteMarkerCleanupDelayDays, 1, MaxCleanupDelayDays),
		checkRange("blob.nonCurrentVersionCleanupDelayDays", cfg.Blob.NonCurrentVersionCleanupDelayDays, 1, MaxCleanupDelayDays),

		checkNATSURL(cfg.NATS.URL),
		checkNATSCreds(cfg.NATS.Creds),
		checkSubjectPrefix(cfg.NATS.SubjectPrefix),
		checkTimeout("nats.natsDrainTimeout", cfg.NATS.NatsDrainTimeout),

		checkRange("db.workerCount", cfg.Db.WorkerCount, 1, MaxDbWorkerCount),
		checkRange("db.workerQueueSize", cfg.Db.WorkerQueueSize, 1, MaxDbWorkerQueueSize),
		checkTimeout("db.requestTimeout", cfg.Db.RequestTimeout),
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

// checkBlobEndpoint reports a missing endpoint or one that is a URL. The value is not
// repeated in the error because a URL can contain a password.
func checkBlobEndpoint(endpoint string) error {
	if strings.ContainsAny(endpoint, "/@") {
		return errors.New("blob.endpoint must be host or host:port, without scheme, user or path")
	}
	return checkRequired("blob.endpoint", endpoint)
}

// checkNATSURL reports a missing URL, or the positions of unusable URLs in the list.
// Checking here matters because errors from the NATS library repeat the URL with its password.
func checkNATSURL(urlList string) error {
	var problems []error
	for i, entry := range strings.Split(urlList, ",") {
		if _, err := parseNATSURL(entry); err != nil {
			problems = append(problems, fmt.Errorf("nats.url: entry %d %w", i+1, err))
		}
	}
	return errors.Join(problems...)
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
