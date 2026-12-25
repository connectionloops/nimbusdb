package configurations

import "testing"

// TestRedactNATSURL checks that no part of a credential survives, whatever its form.
func TestRedactNATSURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{"no credentials", "nats://host:4222", "nats://host:4222"},
		{"no scheme", "host:4222", "nats://host:4222"},
		{"other scheme", "tls://host", "tls://host"},
		{"user and password", "nats://user:secret@host:4222", "nats://xxxxx@host:4222"},
		{"credentials without scheme", "user:secret@host", "nats://xxxxx@host"},
		{"token", "nats://secret@host", "nats://xxxxx@host"},
		{"one bad entry hides all", "nats://good:1,nats://u:secret@host:port", "[invalid URL]"},
		{"unescaped comma in password", "nats://user:12,secret@host", "[invalid URL]"},
		{"unescaped comma in token", "nats://12,secret@host", "[invalid URL]"},
		{"list", "nats://u:secret@a:1, nats://u:secret@b:2,c", "nats://xxxxx@a:1,nats://xxxxx@b:2,nats://c"},
		{"query", "nats://host?password=secret", "nats://host"},
		{"unparsable", "nats://u:secret@host:port", "[invalid URL]"},
		{"unescaped slash in token", "nats://sec/ret@host", "[invalid URL]"},
		{"unescaped hash in password", "nats://user:12#secret@host", "[invalid URL]"},
		{"empty", "", "[invalid URL]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RedactNATSURL(tt.url); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
