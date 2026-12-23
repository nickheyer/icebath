package web

import (
	"bufio"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	parallelconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/parallel/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// TestPostKeepsCredentialsOnTheirOrigin verifies that redirects preserve API key, custom headers, and query credentials only on the same origin.
func TestPostKeepsCredentialsOnTheirOrigin(t *testing.T) {
	o := serve(t)
	cfg := settings(t, o, true)
	b := backends{transports: new(sync.Map)}
	for _, c := range o.cases() {
		o.route(c.to)
		body, err := b.post(context.Background(), cfg, "header-secret", "/v1beta/search", map[string]any{"objective": "words"}, false)
		if err != nil || string(body) != "{}" {
			t.Fatalf("%s: post() = %q, err = %v", c.name, body, err)
		}
		hops := o.taken()
		if len(hops) != 2 {
			t.Fatalf("%s: expected 2 hops, got %+v", c.name, hops)
		}
		first, next := hops[0], hops[1]
		if first.path != "/gateway/v1beta/search" || first.header.Get("X-Api-Key") != "header-secret" ||
			first.header.Get("X-Gateway-Token") != "extra-secret" || first.query.Get("key") != "query-secret" {
			t.Fatalf("%s: unexpected first request %+v", c.name, first)
		}
		to, err := url.Parse(c.to)
		if err != nil {
			t.Fatal(err)
		}
		if next.path != "/next" || next.host != to.Host || next.secure != (to.Scheme == "https") || next.method != http.MethodGet {
			t.Fatalf("%s: unexpected redirect request %+v", c.name, next)
		}
		sent := []string{next.header.Get("X-Api-Key"), next.header.Get("X-Gateway-Token"), next.query.Get("key")}
		if c.kept && !slices.Equal(sent, []string{"header-secret", "extra-secret", "query-secret"}) {
			t.Errorf("%s: same-origin redirect lost credentials: %+v", c.name, next)
		}
		if !c.kept && (!slices.Equal(sent, []string{"", "", ""}) || next.query.Has("key") || next.referer != "") {
			t.Errorf("%s: cross-origin redirect leaked credentials: %+v", c.name, next)
		}
	}
}

// TestSendChecksRedirectsOffTheOrigin verifies that send follows same-origin redirects and blocks cross-origin redirects to private addresses.
func TestSendChecksRedirectsOffTheOrigin(t *testing.T) {
	o := serve(t)
	cfg := settings(t, o, false)
	b := backends{transports: new(sync.Map)}
	target := endpoint(strings.TrimSpace(cfg.GetString(parallelconfig.BaseURL)), "/v1beta/search")
	for _, c := range o.cases() {
		o.route(c.to)
		response, err := b.send(context.Background(), cfg, target, []byte(`{"objective":"words"}`), headers("header-secret", nil, false, 0))
		hops := o.taken()
		_, blocked := errors.AsType[*web.BlockedError](err)
		switch {
		case c.kept && (err != nil || response.Status != http.StatusOK || len(hops) != 2):
			t.Errorf("%s: same-origin redirect got %v after %+v", c.name, err, hops)
		case !c.kept && (!blocked || len(hops) != 1):
			t.Errorf("%s: private redirect got %v after %+v", c.name, err, hops)
		}
	}
}

// TestSendStopsAtTheRedirectLimit verifies that redirect loops stop after 10 requests with a non-BlockedError.
func TestSendStopsAtTheRedirectLimit(t *testing.T) {
	o := serve(t)
	cfg := settings(t, o, true)
	b := backends{transports: new(sync.Map)}
	o.route("")
	_, err := b.send(context.Background(), cfg, o.home+"/loop", []byte(`{"objective":"words"}`), headers("header-secret", nil, false, 0))
	hops := o.taken()
	if err == nil || len(hops) != 10 {
		t.Fatalf("redirect loop returned %v after %d requests", err, len(hops))
	}
	if _, ok := errors.AsType[*web.BlockedError](err); ok {
		t.Fatalf("redirect loop returned BlockedError: %v", err)
	}
	for i, hop := range hops {
		if hop.path != "/loop" || hop.header.Get("X-Api-Key") != "header-secret" {
			t.Fatalf("loop request %d unexpected: %+v", i, hop)
		}
	}
}

// settings builds a test config with Parallel settings, credential headers/query params, and PrivateURLs toggled.
func settings(t *testing.T, o *origins, private bool) *config.Config {
	t.Helper()
	t.Setenv("PARALLEL_BASE_URL", o.home+"/gateway?key=query-secret")
	t.Setenv("PARALLEL_CUSTOM_HEADERS", "X-Gateway-Token: extra-secret")
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: private},
		{Key: webconfig.FakeIPRanges, Title: "Fake IP ranges", Default: []string{}},
	}}})
	parallelconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// redirect describes a redirect target and whether credentials should be preserved.
type redirect struct {
	name, to string
	kept     bool
}

// cases returns test redirects covering same-origin and scheme, host, and port changes.
func (o *origins) cases() []redirect {
	return []redirect{
		{"same origin", o.home + "/next", true},
		{"scheme", o.secure + "/next", false},
		{"host", o.mapped + "/next", false},
		{"port", o.other + "/next", false},
	}
}

// hop records one HTTP request received by a test server.
type hop struct {
	secure                      bool
	method, host, path, referer string
	header                      http.Header
	query                       url.Values
}

// origins serves a single test handler over HTTP, HTTPS, IPv4-mapped IPv6, and a second port.
type origins struct {
	home, secure, mapped, other string

	mu   sync.Mutex
	to   string
	hops []hop
}

// serve starts the loopback test servers and configures SSL_CERT_FILE to trust the TLS listener.
func serve(t *testing.T) *origins {
	t.Helper()
	o := &origins{}
	shared, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shared.Close() })
	cleartext := &side{Listener: shared, conns: make(chan net.Conn), done: make(chan struct{})}
	sealed := &side{Listener: shared, conns: make(chan net.Conn), done: make(chan struct{})}
	go sniff(shared, cleartext, sealed)
	home := httptest.NewUnstartedServer(o)
	home.Listener.Close()
	home.Listener = cleartext
	home.Start()
	t.Cleanup(home.Close)
	encrypted := httptest.NewUnstartedServer(o)
	encrypted.Listener.Close()
	encrypted.Listener = sealed
	encrypted.StartTLS()
	t.Cleanup(encrypted.Close)
	other := httptest.NewServer(o)
	t.Cleanup(other.Close)
	authority := filepath.Join(t.TempDir(), "authority.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: encrypted.Certificate().Raw})
	if err := os.WriteFile(authority, certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", authority)
	_, port, err := net.SplitHostPort(shared.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	o.home, o.secure, o.other = home.URL, encrypted.URL, other.URL
	o.mapped = "http://" + net.JoinHostPort("::ffff:127.0.0.1", port)
	return o
}

// route sets the redirect target for search calls and clears recorded hops.
func (o *origins) route(to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.to, o.hops = to, nil
}

// taken returns the hops recorded since the last route call.
func (o *origins) taken() []hop {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.hops)
}

func (o *origins) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.hops = append(o.hops, hop{secure: r.TLS != nil, method: r.Method, host: r.Host, path: r.URL.Path, referer: r.Referer(),
		header: r.Header.Clone(), query: r.URL.Query()})
	to := o.to
	o.mu.Unlock()
	switch r.URL.Path {
	case "/gateway/v1beta/search":
		http.Redirect(w, r, to+"?"+r.URL.RawQuery, http.StatusFound)
		return
	case "/loop":
		http.Redirect(w, r, "/loop", http.StatusFound)
		return
	}
	io.Copy(io.Discard, r.Body)
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}

// side is a net.Listener half fed connections by sniff.
type side struct {
	net.Listener
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (s *side) Accept() (net.Conn, error) {
	select {
	case conn := <-s.conns:
		return conn, nil
	case <-s.done:
		return nil, net.ErrClosed
	}
}

func (s *side) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

func (s *side) pass(conn net.Conn) {
	select {
	case s.conns <- conn:
	case <-s.done:
		conn.Close()
	}
}

// sniff routes TLS ClientHello connections to sealed and plaintext connections to cleartext.
func sniff(shared net.Listener, cleartext, sealed *side) {
	for {
		conn, err := shared.Accept()
		if err != nil {
			return
		}
		go func() {
			reader := bufio.NewReader(conn)
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			first, err := reader.Peek(1)
			conn.SetReadDeadline(time.Time{})
			if err != nil {
				conn.Close()
				return
			}
			to := cleartext
			if first[0] == 0x16 {
				to = sealed
			}
			to.pass(&peeked{Conn: conn, reader: reader})
		}()
	}
}

// peeked wraps a net.Conn with a buffered reader containing the peeked first byte.
type peeked struct {
	net.Conn
	reader *bufio.Reader
}

func (p *peeked) Read(b []byte) (int, error) {
	return p.reader.Read(b)
}
