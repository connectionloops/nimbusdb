package configurations

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// RedactNATSURL returns a NATS URL that is safe to log. In every entry of the
// comma-separated list the whole user part is replaced, because a user without a
// password is a secret token in NATS.
//
// params:
//   - urlList: One NATS URL, or several separated by commas.
//
// return:
//   - string: The list with scheme and host of each entry, and "xxxxx" in place of credentials.
//     "[invalid URL]" if any entry is not usable, because then the others can be parts of a password.
func RedactNATSURL(urlList string) string {
	parsed, err := parseNATSURLs(urlList)
	if err != nil {
		return "[invalid URL]"
	}
	safe := make([]string, len(parsed))
	for i, entry := range parsed {
		safe[i] = entry.Scheme + "://" + entry.Host
		if entry.User != nil {
			safe[i] = entry.Scheme + "://xxxxx@" + entry.Host
		}
	}
	return strings.Join(safe, ",")
}

// parseNATSURLs parses a comma-separated list of NATS URLs. The error names the position
// of every unusable entry and never contains an entry.
func parseNATSURLs(urlList string) ([]*url.URL, error) {
	var parsed []*url.URL
	var problems []error
	for i, entry := range strings.Split(urlList, ",") {
		entryURL, err := parseNATSURL(entry)
		// An unescaped comma in a password looks like the start of a new entry:
		// nats://user:12,34@host. Asking for the scheme tells the two apart.
		if err == nil && i > 0 && entryURL.User != nil && !strings.Contains(entry, "://") {
			err = errors.New("has credentials but no scheme: start it with nats://, " +
				"or write %2C if the comma before it belongs to a password")
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("nats.url: entry %d %w", i+1, err))
		}
		parsed = append(parsed, entryURL)
	}
	return parsed, errors.Join(problems...)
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
