package functional

import (
	"net/http"
	"testing"

	"nimbusdb-e2e/harness"
)

// TestHTTPEndpoints covers GET and HEAD on the three endpoints and nothing else.
func TestHTTPEndpoints(t *testing.T) {
	t.Parallel()
	server := harness.OpenShared(t).HTTP

	for _, path := range []string{"/health", "/ready", "/metrics"} {
		if status := server.Status(path); status != http.StatusOK {
			t.Errorf("GET %s answers %d, want 200", path, status)
		}
		// HTTP libraries drop a body that must not be there, so this looks at the connection itself.
		if status, rest := server.RawHead(path); status != http.StatusOK || rest != "" {
			t.Errorf("HEAD %s answers %d followed by %q, want 200 and nothing", path, status, rest)
		}
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			status, _, err := server.Do(method, path)
			if err != nil || status < 400 || status >= 500 {
				t.Errorf("%s %s: status %d, error %v; want a 4xx", method, path, status, err)
			}
		}
	}
	if status := server.Status("/no-such-page"); status != http.StatusNotFound {
		t.Errorf("an unknown path answers %d, want 404", status)
	}
}
