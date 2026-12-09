package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// pathToken is a synthetic cloud browser key in a path segment: 40 characters that are no DevTools target id
const pathToken = "k1e2y3s4e5c6r7e8t9p0a1t2h3t4o5k6e7n8x9y0"

// endpointSecrets lists the synthetic keys the masking tests put into a browser address: a query key, a user info password and a path token
var endpointSecrets = []string{"key-secret-a", "pass-secret-a", pathToken}

// A browser_exec connection that fails gives the endpoint and the dial failure with the query key, the path token and the password masked
// by the profile's sayer, as browser_exec passes it, and still gives the host. The websocket library repeats the whole endpoint when it
// does not parse, refuses user info in one that does, and names the host and port when nothing answers there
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
			t.Fatalf("%s: the connection opened", c.host)
		}
		said := err.Error()
		for _, secret := range endpointSecrets {
			if strings.Contains(said, secret) {
				t.Errorf("%s: the failure shows %s: %s", c.host, secret, said)
			}
		}
		if !strings.Contains(said, c.host) || !strings.HasPrefix(said, "the browser at ") {
			t.Errorf("the failure does not give %s: %s", c.host, said)
		}
	}
}
