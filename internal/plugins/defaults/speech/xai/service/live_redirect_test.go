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

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// socketKey is the synthetic xAI key and queryKey the synthetic credential query value in every test
const (
	socketKey = "xai-key-0001"
	queryKey  = "query-key-0001"
)

// knock is one opening handshake that a test server took: its path, its raw query and its headers
type knock struct {
	path, query string
	header      http.Header
}

// socketDesk is a test server on loopback. A path it was given a route for answers with a redirect to the route's address, and every
// other path opens a socket and closes it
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

// route makes the path answer with a redirect to the address
func (d *socketDesk) route(path, to string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.routes[path] = to
}

// took returns the handshakes that the desk took since the last call
func (d *socketDesk) took() []knock {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.knocks
	d.knocks = nil
	return out
}

// ws returns the desk's address with the ws scheme
func (d *socketDesk) ws() string {
	return "ws://" + strings.TrimPrefix(d.server.URL, "http://")
}

// mapped returns the desk's address with the ws scheme on [::ffff:127.0.0.1], another host on the same port
func (d *socketDesk) mapped() string {
	return "ws://[::ffff:127.0.0.1]:" + d.server.URL[strings.LastIndexByte(d.server.URL, ':')+1:]
}

// socketDesks starts a desk and closes it when the test ends
func socketDesks(t *testing.T) *socketDesk {
	t.Helper()
	d := &socketDesk{routes: map[string]string{}}
	d.server = httptest.NewServer(d)
	t.Cleanup(d.server.Close)
	return d
}

// keyed reports whether a handshake carried the xAI key, the header that is not portable and the credential query parameter
func keyed(k knock) bool {
	query, _ := url.ParseQuery(k.query)
	return k.header.Get("Authorization") == "Bearer "+socketKey && k.header.Get("X-Trace") == "trace-a" && query.Get("api_key") == queryKey
}

// bare reports whether a handshake carried none of the xAI key, the header that is not portable and the credential query parameter,
// and kept the portable header and the other query parameter
func bare(k knock) bool {
	query, _ := url.ParseQuery(k.query)
	_, authorized := k.header["Authorization"]
	_, traced := k.header["X-Trace"]
	return !authorized && !traced && !query.Has("api_key") && !strings.Contains(k.query, queryKey) && query.Get("codec") == "pcm" &&
		k.header.Get("User-Agent") == "agent-a"
}

// TestConnectKeepsTheKeyOnItsOrigin checks that a socket redirect on the first origin keeps the xAI key, and that once the chain leaves
// that origin (another port, another host on the same port, or a hop off it and back) every later handshake keeps the portable headers
// and the other query parameters and loses the key, the header that is not portable and the credential query parameter
func TestConnectKeepsTheKeyOnItsOrigin(t *testing.T) {
	home, other := socketDesks(t), socketDesks(t)
	env := httpx.Env(func(string) string { return "" })
	query := "/socket?codec=pcm&api_key=" + queryKey
	for _, c := range []struct {
		name string
		// to is where the start path of home sends the socket
		to string
		// kept reports whether the handshakes after the first keep the credentials
		kept bool
		// lands is the desk the socket opens on
		lands *socketDesk
	}{
		{"a relative address on the origin", query, true, home},
		{"an absolute address on the origin", home.ws() + query, true, home},
		{"another port", other.ws() + query, false, other},
		{"another host on the same port", home.mapped() + query, false, home},
		{"off the origin and back", other.ws() + "/back?codec=pcm&api_key=" + queryKey, false, home},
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
			t.Errorf("%s: the first handshake was %+v", c.name, started)
			continue
		}
		later := append(started[1:], took[other]...)
		if len(later) == 0 {
			t.Errorf("%s: no handshake followed the redirect", c.name)
		}
		for _, k := range later {
			if c.kept && !keyed(k) || !c.kept && !bare(k) {
				t.Errorf("%s: the handshake to %s carried %v with the query %q", c.name, k.path, k.header, k.query)
			}
		}
		if landed := took[c.lands]; len(landed) == 0 || landed[len(landed)-1].path != "/socket" {
			t.Errorf("%s: the socket did not open where the redirects pointed: %+v", c.name, landed)
		}
	}
}

// TestConnectStopsAfterTenRedirects checks that a socket that redirects to itself stops after ten handshakes with the redirect limit,
// each on the origin with the key
func TestConnectStopsAfterTenRedirects(t *testing.T) {
	home := socketDesks(t)
	home.route("/loop", "/loop?codec=pcm&api_key="+queryKey)
	_, err := connect(context.Background(), httpx.Env(func(string) string { return "" }), home.ws()+"/loop?codec=pcm&api_key="+queryKey,
		http.Header{"Authorization": {"Bearer " + socketKey}, "User-Agent": {"agent-a"}, "X-Trace": {"trace-a"}})
	if err == nil || err.Error() != "more than 10 redirects" {
		t.Fatalf("the loop ended with %v", err)
	}
	took := home.took()
	if len(took) != maxRedirects {
		t.Fatalf("the loop took %d handshakes", len(took))
	}
	for _, k := range took {
		if !keyed(k) {
			t.Errorf("a handshake on the origin carried %v with the query %q", k.header, k.query)
		}
	}
}

// TestHandshakeOrigins checks that the redirect rule reads a ws or wss address with the default port of its handshake, so a written
// default port is the same origin, and the other scheme, another port or another host is another origin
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
			t.Errorf("%s and %s share an origin: %v", c.a, c.b, got)
		}
		if a.Scheme != strings.ToLower(c.a[:strings.Index(c.a, ":")]) {
			t.Errorf("handshake changed the address %s it was given", c.a)
		}
	}
}
