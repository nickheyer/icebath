package msgraph

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
)

// graphToken is the synthetic Graph token and graphSecret the synthetic client secret in every test
const (
	graphToken  = "graph-token-0001"
	graphSecret = "graph-secret-0001"
)

// TestOursIsGraphsOrigin checks that the token goes only to an address on the origin of Graph's address: its scheme, its host and its
// effective port. Plain http, another port, another host, a host that only ends with Graph's and an address without a scheme get none
func TestOursIsGraphsOrigin(t *testing.T) {
	for _, c := range []struct {
		graph, address string
		ours           bool
	}{
		{"https://graph.example.test/v1.0", "https://graph.example.test/v1.0/me", true},
		{"https://graph.example.test/v1.0", "https://GRAPH.example.test:443/beta/items?$skiptoken=a", true},
		{"https://graph.example.test:443/v1.0", "https://graph.example.test/v1.0/me", true},
		{"https://graph.example.test/v1.0", "http://graph.example.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "https://graph.example.test:8443/v1.0/me", false},
		{"https://graph.example.test/v1.0", "https://graph.example.test.evil.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "https://evil.test/graph.example.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "//graph.example.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "", false},
	} {
		client := &Client{creds: Credentials{Graph: c.graph}}
		if got := client.ours(c.address); got != c.ours {
			t.Errorf("%s on the Graph address %s is Graph's: %v", c.address, c.graph, got)
		}
	}
}

// tap is a listener that keeps every byte its connections read before any TLS, so a test sees what crossed the wire in clear text
type tap struct {
	net.Listener
	mu   *sync.Mutex
	wire *bytes.Buffer
}

func (l tap) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return tapped{Conn: conn, tap: l}, nil
}

// tapped is one connection of a tap
type tapped struct {
	net.Conn
	tap tap
}

func (c tapped) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.tap.mu.Lock()
	c.tap.wire.Write(p[:n])
	c.tap.mu.Unlock()
	return n, err
}

// graphVisit is one request that a test server took: its path and its Authorization header
type graphVisit struct {
	path, authorization string
}

// graphDesk is a test server on loopback that records each request. As Graph, it gives a token at the token path and answers the first
// page of a collection with the next link it was given
type graphDesk struct {
	server *httptest.Server

	mu     sync.Mutex
	next   string
	visits []graphVisit
}

func (d *graphDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	d.mu.Lock()
	d.visits = append(d.visits, graphVisit{path: r.URL.Path, authorization: r.Header.Get("Authorization")})
	next := d.next
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/tenant-a/oauth2/v2.0/token":
		io.WriteString(w, `{"access_token":"`+graphToken+`","expires_in":3600}`)
	case "/v1.0/items":
		json.NewEncoder(w).Encode(map[string]any{"value": []string{"first"}, "@odata.nextLink": next})
	default:
		json.NewEncoder(w).Encode(map[string]any{"value": []string{strings.TrimPrefix(r.URL.Path, "/v1.0/")}})
	}
}

// took returns the requests that the desk took since the last call
func (d *graphDesk) took() []graphVisit {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.visits
	d.visits = nil
	return out
}

// TestCollectSendsTheTokenOnlyToGraph checks the next links of a collection on a TLS Graph: a next link on Graph's origin gets the token,
// and a next link on another port, on another host on the same port, or on plain http to Graph's own host and port gets none. The bytes
// that cross the wire in clear text never hold the token or the client secret
func TestCollectSendsTheTokenOnlyToGraph(t *testing.T) {
	var mu sync.Mutex
	wire := &bytes.Buffer{}
	home := &graphDesk{}
	home.server = httptest.NewUnstartedServer(home)
	home.server.Listener = tap{Listener: home.server.Listener, mu: &mu, wire: wire}
	home.server.StartTLS()
	t.Cleanup(home.server.Close)
	other := &graphDesk{}
	other.server = httptest.NewServer(other)
	t.Cleanup(other.server.Close)
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: home.server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", roots)
	cfg := config.New(t.TempDir())
	graph := New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for key, value := range map[string]any{msgraphconfig.TenantID: "tenant-a", msgraphconfig.ClientID: "client-a",
		msgraphconfig.ClientSecret: graphSecret, msgraphconfig.Authority: home.server.URL, msgraphconfig.GraphURL: home.server.URL + "/v1.0"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	client, err := graph.Client(cfg)
	if err != nil {
		t.Fatal(err)
	}
	port := home.server.URL[strings.LastIndexByte(home.server.URL, ':')+1:]
	for _, c := range []struct {
		name, next string
		// lands is the desk the next page goes to, nil for none that answers it, and keyed whether the next page gets the token
		lands *graphDesk
		keyed bool
	}{
		{"Graph's origin", home.server.URL + "/v1.0/second", home, true},
		{"another port", other.server.URL + "/v1.0/second", other, false},
		{"another host on the same port", "https://[::ffff:127.0.0.1]:" + port + "/v1.0/second", home, false},
		{"plain http to Graph's host and port", "http://127.0.0.1:" + port + "/v1.0/second", nil, false},
	} {
		home.mu.Lock()
		home.next = c.next
		home.mu.Unlock()
		items, err := client.Collect(context.Background(), "/items", nil)
		visits := map[*graphDesk][]graphVisit{home: home.took(), other: other.took()}
		first := visits[home]
		for len(first) > 0 && first[0].path == "/tenant-a/oauth2/v2.0/token" {
			first = first[1:]
		}
		if len(first) == 0 || first[0].path != "/v1.0/items" || first[0].authorization != "Bearer "+graphToken {
			t.Errorf("%s: the first page took %+v", c.name, visits[home])
			continue
		}
		visits[home] = first[1:]
		if c.lands == nil {
			if err == nil {
				t.Errorf("%s: the collection read %d items", c.name, len(items))
			}
		} else if err != nil || len(items) != 2 || string(items[1]) != `"second"` {
			t.Errorf("%s: the collection read %q and %v", c.name, items, err)
		}
		for desk, taken := range visits {
			for _, v := range taken {
				if desk != c.lands || v.path != "/v1.0/second" || (v.authorization == "Bearer "+graphToken) != c.keyed ||
					!c.keyed && v.authorization != "" {
					t.Errorf("%s: a desk took %+v", c.name, v)
				}
			}
		}
		mu.Lock()
		seen := wire.String()
		mu.Unlock()
		if strings.Contains(seen, graphToken) || strings.Contains(seen, graphSecret) {
			t.Errorf("%s: the token or the secret crossed the wire in clear text", c.name)
		}
	}
}
