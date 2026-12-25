package functional

import (
	"mime"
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
	for _, path := range []string{"/", "/no-such-page", "/health/more"} {
		if status := server.Status(path); status != http.StatusNotFound {
			t.Errorf("the unknown path %s answers %d, want 404", path, status)
		}
	}
}

// TestMetricsAreClassicPrometheusText asks like a scraper that would prefer OpenMetrics. Its format differs in details
// such as the names of counters, so dashboards and alerts would change with it.
func TestMetricsAreClassicPrometheusText(t *testing.T) {
	t.Parallel()
	server := harness.OpenShared(t).HTTP
	for _, accept := range []string{"*/*", "text/plain;version=0.0.4", "application/openmetrics-text;version=1.0.0,text/plain;version=0.0.4;q=0.5"} {
		kind := server.ContentType("/metrics", accept)
		if media, parameters, err := mime.ParseMediaType(kind); err != nil || media != "text/plain" || parameters["version"] != "0.0.4" {
			t.Errorf("/metrics is served as %q to a client that accepts %s, want text/plain with version=0.0.4", kind, accept)
		}
	}
}
