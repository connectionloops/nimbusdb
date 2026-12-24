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
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			status, body, err := server.Do(method, path)
			if err != nil || status != http.StatusOK {
				t.Errorf("%s %s: status %d, error %v; want 200", method, path, status, err)
			}
			if method == http.MethodHead && len(body) > 0 {
				t.Errorf("HEAD %s has a body", path)
			}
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
