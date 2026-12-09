package terminal

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// hop is one request that a bench server took: the method, the path and the headers
type hop struct {
	method string
	path   string
	header http.Header
}

// bench is a loopback test server that records each request and then answers it with its handler
type bench struct {
	server *httptest.Server
	mu     sync.Mutex
	hops   []hop
}

// newBench starts a bench server on 127.0.0.1 that answers each request with answer
func newBench(t *testing.T, answer http.HandlerFunc) *bench {
	t.Helper()
	b := &bench{}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.hops = append(b.hops, hop{method: r.Method, path: r.URL.Path, header: r.Header.Clone()})
		b.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(b.server.Close)
	return b
}

// taken returns the requests that the bench server recorded
func (b *bench) taken() []hop {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]hop(nil), b.hops...)
}

// port returns the bench server port
func (b *bench) port() int {
	return b.server.Listener.Addr().(*net.TCPAddr).Port
}

// TestReloadSendsTheKey checks that a reload posts the management key to the management address and succeeds on status 200
func TestReloadSendsTheKey(t *testing.T) {
	home := newBench(t, func(http.ResponseWriter, *http.Request) {})
	if err := reload(context.Background(), "127.0.0.1", home.port(), "mgmt-key-a"); err != nil {
		t.Fatal(err)
	}
	hops := home.taken()
	if len(hops) != 1 || hops[0].method != http.MethodPost || hops[0].path != "/v1/reload" {
		t.Fatalf("the management address took %+v", hops)
	}
	if got := hops[0].header.Get("Authorization"); got != "Bearer mgmt-key-a" {
		t.Errorf("the management address got Authorization = %q", got)
	}
}

// TestReloadRefusesRedirects checks that a redirect from the management address fails the reload with the redirect status. Neither
// another loopback port nor another host name on the same port gets a second request, so the key stays with the management address
func TestReloadRefusesRedirects(t *testing.T) {
	// The other server starts first, so its address is set before a home server can answer a request
	other := newBench(t, func(http.ResponseWriter, *http.Request) {})
	targets := map[string]func(r *http.Request) string{
		"another port": func(*http.Request) string { return other.server.URL + "/v1/reload" },
		"another host on the same port": func(r *http.Request) string {
			_, port, _ := net.SplitHostPort(r.Host)
			return "http://[::ffff:127.0.0.1]:" + port + "/v1/reload"
		},
	}
	for name, to := range targets {
		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect} {
			home := newBench(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", to(r))
				w.WriteHeader(status)
			})
			err := reload(context.Background(), "127.0.0.1", home.port(), "mgmt-key-a")
			if err == nil || !strings.Contains(err.Error(), "unexpected status "+strconv.Itoa(status)) {
				t.Errorf("%s, %d: the reload ended with %v", name, status, err)
			}
			if hops := home.taken(); len(hops) != 1 || hops[0].header.Get("Authorization") != "Bearer mgmt-key-a" {
				t.Errorf("%s, %d: the management address took %+v", name, status, hops)
			}
			if hops := other.taken(); len(hops) != 0 {
				t.Errorf("%s, %d: the other port took %+v", name, status, hops)
			}
		}
	}
}
