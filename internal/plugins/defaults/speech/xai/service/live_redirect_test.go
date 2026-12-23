package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Synthetic credential values used in redirect tests.
const (
	socketKey = "xai-key-0001"
	queryKey  = "query-key-0001"
)

// knock records a single handshake request received by the test server.
type knock struct {
	path, query string
	header      http.Header
}

// socketDesk is a loopback test server that redirects configured paths and upgrades all other paths.
type socketDesk struct {
	server *httptest.Server

	mu     sync.Mutex
	routes map[string]string
	knocks []knock
}

func (d *socketDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	d.knocks = append(d.knocks, knock{path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone()})
	to, moved := d.routes[r.URL.Path]
	d.mu.Unlock()
	if moved {
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	if conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil); err == nil {
		conn.Close()
	}
}

// route configures path to respond with a temporary redirect to to.
func (d *socketDesk) route(path, to string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.routes[path] = to
}

// took returns and clears recorded handshakes.
func (d *socketDesk) took() []knock {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.knocks
	d.knocks = nil
	return out
}

// ws returns the server URL using the ws scheme.
func (d *socketDesk) ws() string {
	return "ws://" + strings.TrimPrefix(d.server.URL, "http://")
}

// mapped returns the server URL on [::ffff:127.0.0.1] using the same port.
func (d *socketDesk) mapped() string {
	return "ws://[::ffff:127.0.0.1]:" + d.server.URL[strings.LastIndexByte(d.server.URL, ':')+1:]
}

// socketDesks starts a test server and registers cleanup.
func socketDesks(t *testing.T) *socketDesk {
	t.Helper()
	d := &socketDesk{routes: map[string]string{}}
	d.server = httptest.NewServer(d)
	t.Cleanup(d.server.Close)
	return d
}

// keyed reports whether a handshake included the Authorization key, X-Trace header, and api_key query parameter.
func keyed(k knock) bool {
	query, _ := url.ParseQuery(k.query)
	return k.header.Get("Authorization") == "Bearer "+socketKey && k.header.Get("X-Trace") == "trace-a" && query.Get("api_key") == queryKey
}

// bare reports whether a handshake stripped sensitive headers and query parameters while preserving User-Agent and codec.
func bare(k knock) bool {
	query, _ := url.ParseQuery(k.query)
	_, authorized := k.header["Authorization"]
	_, traced := k.header["X-Trace"]
	return !authorized && !traced && !query.Has("api_key") && !strings.Contains(k.query, queryKey) && query.Get("codec") == "pcm" &&
		k.header.Get("User-Agent") == "agent-a"
}

// TestConnectKeepsTheKeyOnItsOrigin verifies that same-origin redirects preserve credentials while cross-origin redirects strip sensitive
// headers and query parameters.
func TestConnectKeepsTheKeyOnItsOrigin(t *testing.T) {
	home, other := socketDesks(t), socketDesks(t)
	env := httpx.Env(func(string) string { return "" })
	query := "/socket?codec=pcm&api_key=" + queryKey
	for _, c := range []struct {
		name string
		// Redirect target for /start.
		to string
		// Whether follow-up handshakes preserve credentials.
		kept bool
		// Server where the WebSocket finally connects.
		lands *socketDesk
	}{
		{"relative same-origin redirect", query, true, home},
		{"absolute same-origin redirect", home.ws() + query, true, home},
		{"different port", other.ws() + query, false, other},
		{"different host on same port", home.mapped() + query, false, home},
		{"cross-origin and back", other.ws() + "/back?codec=pcm&api_key=" + queryKey, false, home},
	} {
		home.route("/start", c.to)
		other.route("/back", home.ws()+query)
		conn, err := connect(context.Background(), env, home.ws()+"/start?codec=pcm&api_key="+queryKey,
			http.Header{"Authorization": {"Bearer " + socketKey}, "User-Agent": {"agent-a"}, "X-Trace": {"trace-a"}})
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		conn.Close()
		took := map[*socketDesk][]knock{home: home.took(), other: other.took()}
		started := took[home]
		if len(started) == 0 || started[0].path != "/start" || !keyed(started[0]) {
			t.Errorf("%s: unexpected first handshake %+v", c.name, started)
			continue
		}
		later := append(started[1:], took[other]...)
		if len(later) == 0 {
			t.Errorf("%s: expected redirect handshake", c.name)
		}
		for _, k := range later {
			if c.kept && !keyed(k) || !c.kept && !bare(k) {
				t.Errorf("%s: handshake to %s had headers %v and query %q", c.name, k.path, k.header, k.query)
			}
		}
		if landed := took[c.lands]; len(landed) == 0 || landed[len(landed)-1].path != "/socket" {
			t.Errorf("%s: unexpected final handshakes on target server: %+v", c.name, landed)
		}
	}
}

// TestConnectStopsAfterTenRedirects verifies that self-redirects stop after maxRedirects same-origin attempts.
func TestConnectStopsAfterTenRedirects(t *testing.T) {
	home := socketDesks(t)
	home.route("/loop", "/loop?codec=pcm&api_key="+queryKey)
	_, err := connect(context.Background(), httpx.Env(func(string) string { return "" }), home.ws()+"/loop?codec=pcm&api_key="+queryKey,
		http.Header{"Authorization": {"Bearer " + socketKey}, "User-Agent": {"agent-a"}, "X-Trace": {"trace-a"}})
	if err == nil || err.Error() != "more than 10 redirects" {
		t.Fatalf("expected redirect limit error, got %v", err)
	}
	took := home.took()
	if len(took) != maxRedirects {
		t.Fatalf("got %d handshakes, want %d", len(took), maxRedirects)
	}
	for _, k := range took {
		if !keyed(k) {
			t.Errorf("same-origin handshake had headers %v and query %q", k.header, k.query)
		}
	}
}

// TestHandshakeOrigins verifies that ws and wss URLs map to default HTTP/HTTPS ports for origin comparison.
func TestHandshakeOrigins(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"wss://socket.example.test/a", "wss://socket.example.test:443/b", true},
		{"ws://socket.example.test/a", "ws://socket.example.test:80/b", true},
		{"WSS://Socket.Example.Test/a", "wss://socket.example.test/b", true},
		{"wss://socket.example.test/a", "ws://socket.example.test/a", false},
		{"wss://socket.example.test/a", "https://socket.example.test/a", true},
		{"wss://socket.example.test/a", "wss://socket.example.test:8443/a", false},
		{"wss://socket.example.test/a", "wss://other.example.test/a", false},
	} {
		a, err := url.Parse(c.a)
		if err != nil {
			t.Fatal(err)
		}
		b, err := url.Parse(c.b)
		if err != nil {
			t.Fatal(err)
		}
		if got := httpx.SameBaseOrigin(handshake(a).String(), handshake(b).String()); got != c.same {
			t.Errorf("SameBaseOrigin(%s, %s) = %v, want %v", c.a, c.b, got, c.same)
		}
		if a.Scheme != strings.ToLower(c.a[:strings.Index(c.a, ":")]) {
			t.Errorf("handshake mutated scheme of %s", c.a)
		}
	}
}
