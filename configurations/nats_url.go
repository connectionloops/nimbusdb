package configurations

import (
	"errors"
	"net/url"
	"strings"
)

// RedactNATSURL returns a NATS URL that is safe to log. In every entry of the
// comma-separated list the whole user part is replaced, because a user without a
// password is a secret token in NATS. Entries that are not usable are replaced entirely.
//
// params:
//   - urlList: One NATS URL, or several separated by commas.
//
// return:
//   - string: The list with scheme and host of each entry, and "xxxxx" in place of credentials.
func RedactNATSURL(urlList string) string {
	entries := strings.Split(urlList, ",")
	for i, entry := range entries {
		entries[i] = redactEntry(entry)
	}
	return strings.Join(entries, ",")
}

// redactEntry returns scheme and host of one URL, with "xxxxx" in place of credentials.
func redactEntry(entry string) string {
	parsed, err := parseNATSURL(entry)
	if err != nil {
		return "[invalid URL]"
	}
	if parsed.User != nil {
		return parsed.Scheme + "://xxxxx@" + parsed.Host
	}
	return parsed.Scheme + "://" + parsed.Host
}

// parseNATSURL parses one entry of a NATS URL list the way the NATS library does,
// where the scheme is optional. Its errors never contain the entry.
func parseNATSURL(entry string) (*url.URL, error) {
	entry = strings.TrimSpace(entry)
	if !strings.Contains(entry, "://") {
		entry = "nats://" + entry
	}

	parsed, err := url.Parse(entry)
	if err != nil || parsed.Hostname() == "" {
		return nil, errors.New("is not a valid URL")
	}
	// An unescaped "/", "?" or "#" in a password ends the host early, so that a part of
	// the password would be taken for the host.
	if parsed.User == nil && strings.Contains(entry, "@") {
		return nil, errors.New("has special characters in its credentials that must be percent-encoded")
	}
	return parsed, nil
}
