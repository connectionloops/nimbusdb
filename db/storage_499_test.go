package db

import (
	"net/http"
	"testing"

	"NimbusDb/internal/s3fake"
)

// While MinIO shuts down it answers the requests that are still open with status 499.
// For the client of NimbusDb that is "try again later" like every other outage of the
// object store: 503, not 500. This runs with the real storage client, because the
// answer has to be recognised there.
func TestStorageStatus499_Gives503(t *testing.T) {
	captureLog(t)
	tests := []struct {
		name string
		// method is the kind of storage request that is answered with 499
		method  string
		request func(m *model) (int, string)
	}{
		{"point write", http.MethodPut, func(m *model) (int, string) {
			return m.do(m.request(m.servers[0], "0", "k", "value"))
		}},
		{"create-only point write", http.MethodPut, func(m *model) (int, string) {
			return m.do(m.request(m.servers[0], "0", "new", "value", "overwrite", "false"))
		}},
		{"point read", http.MethodGet, func(m *model) (int, string) {
			return m.do(m.request(m.servers[0], "1", "k", ""))
		}},
		{"line write", http.MethodPut, func(m *model) (int, string) {
			return m.do(m.request(m.servers[0], "2", "k", "object"))
		}},
		{"line read", http.MethodGet, func(m *model) (int, string) {
			return m.do(m.request(m.servers[0], "3", "k", ""))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newModel(t, 1)
			// A point object and a line with one object, and the server knows both
			for _, operation := range []string{"0", "2", "1", "3"} {
				if status, body := m.do(m.request(m.servers[0], operation, "k", "old")); status != SuccessCode {
					t.Fatalf("preparing with operation %s = %d %s", operation, status, body)
				}
			}

			m.fake.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != tt.method {
					return false
				}
				s3fake.WriteError(w, 499, "ClientDisconnected")
				return true
			})
			status, body := tt.request(m)
			if status != ErrorCodeUnavailable {
				t.Errorf("reply = %d %s, want 503", status, body)
			}
		})
	}
}
