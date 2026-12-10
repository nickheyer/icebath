package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// pathToken is a synthetic 40-character cloud browser path key distinct from a DevTools target ID.
const pathToken = "k1e2y3s4e5c6r7e8t9p0a1t2h3t4o5k6e7n8x9y0"

// endpointSecrets lists synthetic credentials used in endpoint redaction tests.
var endpointSecrets = []string{"key-secret-a", "pass-secret-a", pathToken}

// TestExecConnectFailureShowsNoKey verifies that execSession.connect errors redact query keys, path tokens, and passwords while preserving the host.
func TestExecConnectFailureShowsNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	for _, c := range []struct{ endpoint, host string }{
		{"wss://user-a:pass-secret-a@[::1/devtools/browser/" + pathToken + "?token=key-secret-a", "[::1"},
		{"wss://user-a:pass-secret-a@cloud.example/" + pathToken + "/devtools/browser/x?apiKey=key-secret-a", "cloud.example"},
		{"ws://" + gone + "/devtools/browser/" + pathToken + "?token=key-secret-a", gone},
	} {
		s := &execSession{}
		err := s.connect(context.Background(), none, c.endpoint, r.sayer(cfg))
		if err == nil {
			s.disconnect()
			t.Fatalf("%s: expected connection error", c.host)
		}
		said := err.Error()
		for _, secret := range endpointSecrets {
			if strings.Contains(said, secret) {
				t.Errorf("%s: error leaked secret %s: %s", c.host, secret, said)
			}
		}
		if !strings.Contains(said, c.host) || !strings.HasPrefix(said, "the browser at ") {
			t.Errorf("error missing host %s or expected prefix: %s", c.host, said)
		}
	}
}
