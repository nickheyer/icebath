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
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// TestEngineRedirectsStayOffPrivateAddresses verifies that same-origin redirects succeed while cross-origin redirects to loopback are blocked before dialing.
func TestEngineRedirectsStayOffPrivateAddresses(t *testing.T) {
	o := serve(t)
	cfg := settings(t, false)
	b := newBrowser(cfg, connected(t, cfg, nil), false)
	for _, c := range o.cases() {
		to, err := url.Parse(c.to)
		if err != nil {
			t.Fatal(err)
		}
		o.route(c.to)
		status, _, err := b.send(context.Background(), http.MethodGet, o.home+"/start", [][2]string{{"q", "words"}}, nil)
		hops := o.taken()
		blocked, refused := errors.AsType[*web.BlockedError](err)
		want := "Blocked redirect to " + to.Host +
			", which is a private, internal, or unverifiable address."
		switch {
		case c.origin && (err != nil || status != http.StatusOK || len(hops) != 2):
			t.Errorf("%s: same-origin redirect got status %d, err %v after %+v", c.name, status, err, hops)
		case !c.origin && (!refused || len(hops) != 1):
			t.Errorf("%s: private redirect got %v after %+v", c.name, err, hops)
		case !c.origin && blocked.Message != want:
			t.Errorf("%s: blocked message = %q, want %q", c.name, blocked.Message, want)
		}
	}
}

// TestEngineRedirectsKeepTheBrowser verifies redirect header, Referer, and cookie scoping when private addresses are permitted.
func TestEngineRedirectsKeepTheBrowser(t *testing.T) {
	o := serve(t)
	cfg := settings(t, true)
	for _, c := range o.cases() {
		b := newBrowser(cfg, connected(t, cfg, nil), false)
		b.header.Set("Referer", o.home+"/")
		b.cookies(o.home, [][2]string{{"pref", "dark"}})
		o.route(c.to)
		status, text, err := b.send(context.Background(), http.MethodGet, o.home+"/start", [][2]string{{"q", "words"}}, nil)
		if err != nil || status != http.StatusOK || text != "ok" {
			t.Fatalf("%s: search returned %d %q: %v", c.name, status, text, err)
		}
		hops := o.taken()
		if len(hops) != 2 {
			t.Fatalf("%s: expected 2 hops, got %+v", c.name, hops)
		}
		first, next := hops[0], hops[1]
		if first.path != "/start" || first.cookie != "pref=dark" || first.header.Get("User-Agent") != b.header.Get("User-Agent") {
			t.Fatalf("%s: unexpected first request %+v", c.name, first)
		}
		to, err := url.Parse(c.to)
		if err != nil {
			t.Fatal(err)
		}
		if next.path != "/next" || next.host != to.Host || next.secure != (to.Scheme == "https") || next.query.Get("q") != "words" {
			t.Fatalf("%s: unexpected redirect request %+v", c.name, next)
		}
		for _, name := range []string{"User-Agent", "Accept", "Accept-Language", "Sec-Fetch-Mode"} {
			if next.header.Get(name) != b.header.Get(name) {
				t.Errorf("%s: redirect missing header %s: %+v", c.name, name, next)
			}
		}
		referer, cookie := "", ""
		if c.origin {
			referer = o.home + "/"
		}
		if c.jar {
			cookie = "pref=dark"
		}
		if next.referer != referer || next.cookie != cookie {
			t.Errorf("%s: redirect got Referer %q and Cookie %q, want %q and %q", c.name, next.referer, next.cookie, referer, cookie)
		}
	}
}

// TestTheFormStaysOnTheEngineOrigin verifies that 307 redirects repost form bodies only on the same origin and stop without forwarding to another origin.
func TestTheFormStaysOnTheEngineOrigin(t *testing.T) {
	o := serve(t)
	cfg := settings(t, true)
	b := newBrowser(cfg, connected(t, cfg, nil), false)
	for _, c := range o.cases() {
		o.route(c.to)
		status, _, err := b.send(context.Background(), http.MethodPost, o.home+"/post", nil, [][2]string{{"q", "words"}})
		hops := o.taken()
		switch {
		case c.origin && (err != nil || status != http.StatusOK || len(hops) != 2 || hops[1].path != "/next" ||
			hops[1].method != http.MethodPost || hops[1].body != "q=words"):
			t.Errorf("%s: same-origin form redirect got %+v (status %d, err %v)", c.name, hops, status, err)
		case !c.origin && (err != nil || status != http.StatusTemporaryRedirect || len(hops) != 1):
			t.Errorf("%s: cross-origin form redirect got %+v (status %d, err %v)", c.name, hops, status, err)
		}
	}
}

// TestEngineRedirectsStopAtTheLimit verifies that redirect loops stop after 10 requests with a non-BlockedError.
func TestEngineRedirectsStopAtTheLimit(t *testing.T) {
	o := serve(t)
	cfg := settings(t, false)
	b := newBrowser(cfg, connected(t, cfg, nil), false)
	o.route("")
	_, _, err := b.send(context.Background(), http.MethodGet, o.home+"/loop", nil, nil)
	hops := o.taken()
	if err == nil || len(hops) != 10 {
		t.Fatalf("redirect loop returned %v after %d requests", err, len(hops))
	}
	if _, ok := errors.AsType[*web.BlockedError](err); ok {
		t.Fatalf("redirect loop returned BlockedError: %v", err)
	}
	for i, hop := range hops {
		if hop.path != "/loop" || hop.header.Get("User-Agent") != b.header.Get("User-Agent") {
			t.Fatalf("loop request %d unexpected: %+v", i, hop)
		}
	}
}

// TestHopsOffTheEngineOriginAreCheckedAtConnect verifies that the transport blocks private dial targets on cross-origin hops while allowing same-origin requests.
func TestHopsOffTheEngineOriginAreCheckedAtConnect(t *testing.T) {
	o := serve(t)
	cfg := settings(t, false)
	b := newBrowser(cfg, connected(t, cfg, nil), false)
	ask := func(address string, before *http.Request) (*http.Request, error) {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if before != nil {
			request.Response = &http.Response{Request: before}
		}
		response, err := b.client.Transport.RoundTrip(request)
		if err == nil {
			response.Body.Close()
		}
		return request, err
	}
	o.route("")
	first, err := ask(o.home+"/first", nil)
	if err != nil {
		t.Fatalf("engine request failed: %v", err)
	}
	away, err := ask(o.other+"/away", first)
	if _, ok := errors.AsType[*web.BlockedError](err); !ok {
		t.Fatalf("cross-origin private hop succeeded or returned non-BlockedError: %v", err)
	}
	if _, err := ask(o.home+"/back", away); err != nil {
		t.Fatalf("same-origin return hop failed: %v", err)
	}
	if taken := o.taken(); len(taken) != 2 || taken[0].path != "/first" || taken[1].path != "/back" {
		t.Fatalf("unexpected requests recorded: %+v", taken)
	}
}

// TestEngineRedirectsStayOnTheSearchProxy verifies redirect handling through a search proxy, including blocking private targets unless PrivateURLs is enabled.
func TestEngineRedirectsStayOnTheSearchProxy(t *testing.T) {
	cfg := settings(t, false)
	p := &forward{}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	proxy, err := proxyURL(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(cfg, connected(t, cfg, proxy), true)
	b.header.Set("Referer", "http://engine.invalid/")
	send := func(to string) (int, error) {
		t.Helper()
		p.route(to)
		status, _, err := b.send(context.Background(), http.MethodGet, "http://engine.invalid/start", nil, nil)
		return status, err
	}
	status, err := send("http://engine.invalid/next")
	if taken := p.taken(); err != nil || status != http.StatusOK ||
		!slices.Equal(taken, []string{"engine.invalid/start", "engine.invalid/next"}) {
		t.Fatalf("same-origin proxy redirect got %d, %v after %v", status, err, taken)
	}
	_, err = send("http://127.0.0.1:1/next")
	if _, ok := errors.AsType[*web.BlockedError](err); !ok || !slices.Equal(p.taken(), []string{"engine.invalid/start"}) {
		t.Fatalf("private proxy redirect got %v after %v", err, p.taken())
	}
	if err := cfg.Set(webconfig.PrivateURLs, true); err != nil {
		t.Fatal(err)
	}
	status, err = send("http://127.0.0.1:1/next")
	if taken := p.taken(); err != nil || status != http.StatusOK ||
		!slices.Equal(taken, []string{"engine.invalid/start", "127.0.0.1:1/next"}) {
		t.Fatalf("allowed private proxy redirect got %d, %v after %v", status, err, taken)
	}
	if referers := p.referers(); !slices.Equal(referers, []string{"http://engine.invalid/", ""}) {
		t.Fatalf("proxy recorded Referers %q", referers)
	}
}

// settings returns a test config with PrivateURLs set to private and environment proxy variables cleared.
func settings(t *testing.T, private bool) *config.Config {
	t.Helper()
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: private},
		{Key: webconfig.FakeIPRanges, Title: "Fake IP ranges", Default: []string{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// connected creates a search transport and registers idle-connection cleanup on t.
func connected(t *testing.T, cfg *config.Config, proxy *url.URL) *http.Transport {
	t.Helper()
	connections := transport(cfg, proxy)
	t.Cleanup(connections.CloseIdleConnections)
	return connections
}

// redirect describes a redirect target, whether it matches the engine origin, and whether cookies apply.
type redirect struct {
	name, to    string
	origin, jar bool
}

// cases returns test redirects covering same-origin and scheme, host, and port changes.
func (o *origins) cases() []redirect {
	return []redirect{
		{"same origin", o.home + "/next", true, true},
		{"scheme", o.secure + "/next", false, true},
		{"host", o.mapped + "/next", false, false},
		{"port", o.other + "/next", false, true},
	}
}

// hop records one HTTP request received by a test server.
type hop struct {
	secure                                    bool
	method, host, path, referer, cookie, body string
	header                                    http.Header
	query                                     url.Values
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

// route sets the redirect target for /start and /post and clears recorded hops.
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
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	o.mu.Lock()
	o.hops = append(o.hops, hop{secure: r.TLS != nil, method: r.Method, host: r.Host, path: r.URL.Path, referer: r.Referer(),
		cookie: r.Header.Get("Cookie"), body: string(body), header: r.Header.Clone(), query: r.URL.Query()})
	to := o.to
	o.mu.Unlock()
	switch r.URL.Path {
	case "/start":
		http.Redirect(w, r, to+"?"+r.URL.RawQuery, http.StatusFound)
	case "/post":
		http.Redirect(w, r, to, http.StatusTemporaryRedirect)
	case "/loop":
		http.Redirect(w, r, "/loop", http.StatusFound)
	default:
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "ok")
	}
}

// forward mocks an HTTP proxy that redirects /start requests and records each target and Referer.
type forward struct {
	mu       sync.Mutex
	to       string
	asked    []string
	referred []string
}

// route sets the redirect target for /start and clears recorded requests.
func (f *forward) route(to string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.to, f.asked, f.referred = to, nil, nil
}

// taken returns the host and path of each request received since the last route call.
func (f *forward) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

// referers returns the Referer header of each request received since the last route call.
func (f *forward) referers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.referred)
}

func (f *forward) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.asked = append(f.asked, r.URL.Host+r.URL.Path)
	f.referred = append(f.referred, r.Referer())
	to := f.to
	f.mu.Unlock()
	if r.URL.Path == "/start" {
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, "ok")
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
