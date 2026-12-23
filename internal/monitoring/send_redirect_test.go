package monitoring

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	colllogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"

	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
)

// TestPostedKeepsTheTelemetryOnItsOrigin verifies that 307/308 redirects on the same origin preserve POST bodies and headers,
// while cross-origin or method-changing redirects fail without retrying.
func TestPostedKeepsTheTelemetryOnItsOrigin(t *testing.T) {
	o := serveCollector(t)
	tr := &transport{env: func(string) string { return "" }, conns: map[string]*grpc.ClientConn{}}
	t.Cleanup(tr.close)
	headers := map[string]string{"Authorization": "Bearer collector-a", "X-Api-Key": "key-a"}
	keyed := func(h collectorHop) bool {
		return h.header.Get("Authorization") == "Bearer collector-a" && h.header.Get("X-Api-Key") == "key-a"
	}
	for _, secured := range []*tls.Config{nil, {MinVersion: tls.VersionTLS12}} {
		for _, c := range []struct {
			name, to string
			kept     bool
		}{{"same origin", o.home + "/next", true}, {"host", o.mapped + "/next", false}, {"port", o.other + "/next", false}} {
			for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
				http.StatusPermanentRedirect} {
				o.route(status, c.to)
				target := Target{Signal: SignalLogs, Protocol: monitoringconfig.JSON, Address: o.home + "/v1/logs", Headers: headers,
					Shown: "test collector", TLS: secured}
				refused, fail := tr.posted(context.Background(), target, &colllogs.ExportLogsServiceRequest{})
				hops := o.taken()
				if len(hops) == 0 || hops[0].method != http.MethodPost || hops[0].body == "" || !keyed(hops[0]) {
					t.Fatalf("%s %d: unexpected first request %+v", c.name, status, hops)
				}
				resent := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
				switch {
				case c.kept && resent:
					if fail != nil || refused != 0 || len(hops) != 2 || hops[1].method != http.MethodPost || hops[1].path != "/next" ||
						hops[1].body != hops[0].body || !keyed(hops[1]) {
						t.Errorf("%s %d: same-origin redirect failed: hops=%+v fail=%+v", c.name, status, hops, fail)
					}
				case fail == nil || fail.retry || len(hops) != 1 ||
					!strings.Contains(fail.err.Error(), "redirecting to "+c.to+" (not followed)"):
					t.Errorf("%s %d: unexpected redirect result %+v after %+v", c.name, status, fail, hops)
				}
			}
		}
	}
}

// collectorHop records one HTTP request received by the test server.
type collectorHop struct {
	method, path, body string
	header             http.Header
}

// collectorOrigins serves a test handler across primary, IPv4-mapped IPv6, and secondary-port loopback URLs.
type collectorOrigins struct {
	home, mapped, other string

	mu     sync.Mutex
	status int
	to     string
	hops   []collectorHop
}

// serveCollector starts test HTTP servers on loopback.
func serveCollector(t *testing.T) *collectorOrigins {
	t.Helper()
	o := &collectorOrigins{}
	home := httptest.NewServer(o)
	t.Cleanup(home.Close)
	other := httptest.NewServer(o)
	t.Cleanup(other.Close)
	_, port, err := net.SplitHostPort(home.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	o.home, o.other = home.URL, other.URL
	o.mapped = "http://" + net.JoinHostPort("::ffff:127.0.0.1", port)
	return o
}

// route configures the redirect response and resets recorded requests.
func (o *collectorOrigins) route(status int, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.to, o.hops = status, to, nil
}

// taken returns recorded requests since the last route call.
func (o *collectorOrigins) taken() []collectorHop {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.hops)
}

func (o *collectorOrigins) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	o.mu.Lock()
	o.hops = append(o.hops, collectorHop{method: r.Method, path: r.URL.Path, body: string(body), header: r.Header.Clone()})
	status, to := o.status, o.to
	o.mu.Unlock()
	if r.URL.Path == "/v1/logs" {
		w.Header().Set("Location", to)
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}
