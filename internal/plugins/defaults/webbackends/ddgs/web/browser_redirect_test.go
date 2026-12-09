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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
)

// TestEngineRedirectsStayOffPrivateAddresses checks a browser with private addresses refused and the engine on loopback, which the
// browser asks like the address of a search engine. A redirect on the engine's origin is followed, and a redirect to another scheme, host
// or port on loopback is refused before its target gets a request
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
		want := "The search engine redirected the request to " + to.Host +
			", which is a private or internal address or one icebath cannot check, so icebath did not follow the redirect."
		switch {
		case c.origin && (err != nil || status != http.StatusOK || len(hops) != 2):
			t.Errorf("%s: a redirect on the engine's origin ended with %d, %v after %+v", c.name, status, err, hops)
		case !c.origin && (!refused || len(hops) != 1):
			t.Errorf("%s: a redirect into a private network ended with %v after %+v", c.name, err, hops)
		case !c.origin && blocked.Message != want:
			t.Errorf("%s: the refusal says %q", c.name, blocked.Message)
		}
	}
}

// TestEngineRedirectsKeepTheBrowser checks a browser whose settings allow private addresses, so each loopback target stands in for a
// public address. Every redirect is followed. The browser headers go to every hop, the Referer goes only on the engine's origin, and the
// jar sends the engine's cookies to each hop on the engine's host, the way a browser scopes cookies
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
			t.Fatalf("%s: the search answered %d %q: %v", c.name, status, text, err)
		}
		hops := o.taken()
		if len(hops) != 2 {
			t.Fatalf("%s: the servers took %+v", c.name, hops)
		}
		first, next := hops[0], hops[1]
		if first.path != "/start" || first.cookie != "pref=dark" || first.header.Get("User-Agent") != b.header.Get("User-Agent") {
			t.Fatalf("%s: the first request came in the form %+v", c.name, first)
		}
		to, err := url.Parse(c.to)
		if err != nil {
			t.Fatal(err)
		}
		if next.path != "/next" || next.host != to.Host || next.secure != (to.Scheme == "https") || next.query.Get("q") != "words" {
			t.Fatalf("%s: the redirect came in the form %+v", c.name, next)
		}
		for _, name := range []string{"User-Agent", "Accept", "Accept-Language", "Sec-Fetch-Mode"} {
			if next.header.Get(name) != b.header.Get(name) {
				t.Errorf("%s: the redirect lost the browser header %s: %+v", c.name, name, next)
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
			t.Errorf("%s: the redirect took the Referer %q and the cookies %q", c.name, next.referer, next.cookie)
		}
	}
}

// TestTheFormStaysOnTheEngineOrigin checks that a 307 answer to a search form sends the form again on the engine's origin, and that a
// 307 to another origin is the answer the browser reads, with no request to that origin, even where the settings allow its address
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
			t.Errorf("%s: the form on the engine's origin came to %+v: %d, %v", c.name, hops, status, err)
		case !c.origin && (err != nil || status != http.StatusTemporaryRedirect || len(hops) != 1):
			t.Errorf("%s: the form bound for another origin came to %+v: %d, %v", c.name, hops, status, err)
		}
	}
}

// TestEngineRedirectsStopAtTheLimit checks that a browser follows a redirect loop on the engine's origin for 10 requests with its
// headers, then stops with an error that is not a BlockedError
func TestEngineRedirectsStopAtTheLimit(t *testing.T) {
	o := serve(t)
	cfg := settings(t, false)
	b := newBrowser(cfg, connected(t, cfg, nil), false)
	o.route("")
	_, _, err := b.send(context.Background(), http.MethodGet, o.home+"/loop", nil, nil)
	hops := o.taken()
	if err == nil || len(hops) != 10 {
		t.Fatalf("a redirect loop ended with %v after %d requests", err, len(hops))
	}
	if _, ok := errors.AsType[*web.BlockedError](err); ok {
		t.Fatalf("a redirect loop was refused as a blocked address: %v", err)
	}
	for i, hop := range hops {
		if hop.path != "/loop" || hop.header.Get("User-Agent") != b.header.Get("User-Agent") {
			t.Fatalf("request %d of the loop came in the form %+v", i, hop)
		}
	}
}

// TestHopsOffTheEngineOriginAreCheckedAtConnect checks the browser transport with private addresses refused: the engine's address goes
// through, a hop to another origin cannot connect to a private address even where it got past the redirect check, and a hop back on the
// engine's origin goes through again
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
		t.Fatalf("the engine's address failed: %v", err)
	}
	away, err := ask(o.other+"/away", first)
	if _, ok := errors.AsType[*web.BlockedError](err); !ok {
		t.Fatalf("a hop to another origin connected to a private address: %v", err)
	}
	if _, err := ask(o.home+"/back", away); err != nil {
		t.Fatalf("a hop back on the engine's origin failed: %v", err)
	}
	if taken := o.taken(); len(taken) != 2 || taken[0].path != "/first" || taken[1].path != "/back" {
		t.Fatalf("the servers took %+v", taken)
	}
}

// TestEngineRedirectsStayOnTheSearchProxy checks a browser behind the search's own proxy. A redirect on the engine's origin goes through
// the proxy with no address check, a redirect to a private address is refused while the settings refuse those, and once the settings
// allow it the hop goes through the proxy too, without the Referer, and never to the address itself, where nothing listens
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
		t.Fatalf("a redirect on the engine's origin ended with %d, %v after %v", status, err, taken)
	}
	_, err = send("http://127.0.0.1:1/next")
	if _, ok := errors.AsType[*web.BlockedError](err); !ok || !slices.Equal(p.taken(), []string{"engine.invalid/start"}) {
		t.Fatalf("a redirect into a private network ended with %v after %v", err, p.taken())
	}
	if err := cfg.Set(webconfig.PrivateURLs, true); err != nil {
		t.Fatal(err)
	}
	status, err = send("http://127.0.0.1:1/next")
	if taken := p.taken(); err != nil || status != http.StatusOK ||
		!slices.Equal(taken, []string{"engine.invalid/start", "127.0.0.1:1/next"}) {
		t.Fatalf("an allowed redirect ended with %d, %v after %v", status, err, taken)
	}
	if referers := p.referers(); !slices.Equal(referers, []string{"http://engine.invalid/", ""}) {
		t.Fatalf("the proxy took the Referers %q", referers)
	}
}

// settings returns the default profile with the web settings that web.SafeURL and web.Client read, and with no proxy in the environment,
// so every request of a search without its own proxy goes straight to loopback. The private argument sets whether the web checks allow
// private addresses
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

// connected returns the connections of one search for the settings, through the proxy when it is not nil, and closes their idle
// connections as the test ends
func connected(t *testing.T, cfg *config.Config, proxy *url.URL) *http.Transport {
	t.Helper()
	connections := transport(cfg, proxy)
	t.Cleanup(connections.CloseIdleConnections)
	return connections
}

// redirect is one redirect target, whether it is on the engine's origin, and whether the jar scopes the engine's cookies to its host
type redirect struct {
	name, to    string
	origin, jar bool
}

// cases returns a redirect on the engine's origin and one redirect for each change of scheme, host and port. Cookies ignore the scheme
// and the port, so only the change of host leaves the engine's cookies behind
func (o *origins) cases() []redirect {
	return []redirect{
		{"same origin", o.home + "/next", true, true},
		{"scheme", o.secure + "/next", false, true},
		{"host", o.mapped + "/next", false, false},
		{"port", o.other + "/next", false, true},
	}
}

// hop is one request that a test server took
type hop struct {
	secure                                    bool
	method, host, path, referer, cookie, body string
	header                                    http.Header
	query                                     url.Values
}

// origins serves one handler at four addresses on loopback. home is plain HTTP, secure is TLS on the same port, mapped is the home port
// under its IPv4-mapped IPv6 host, and other is plain HTTP on a second port. /start redirects to the address in to with the query passed
// along, /post answers 307 with the address in to, so the form goes again, /loop redirects to itself, and every other path answers ok
type origins struct {
	home, secure, mapped, other string

	mu   sync.Mutex
	to   string
	hops []hop
}

// serve starts the test servers and trusts their TLS certificate through SSL_CERT_FILE, which every client in the profile reads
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

// route sets where /start and /post redirect, and forgets the requests taken so far
func (o *origins) route(to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.to, o.hops = to, nil
}

// taken returns the requests that the servers took since the last route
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

// forward stands in for the search's proxy: it takes each request in the absolute form a client sends to a proxy, answers /start with a
// redirect to the address in to and every other path with ok, and keeps the host and path and the Referer of each request
type forward struct {
	mu       sync.Mutex
	to       string
	asked    []string
	referred []string
}

// route sets where /start redirects, and forgets the requests taken so far
func (f *forward) route(to string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.to, f.asked, f.referred = to, nil, nil
}

// taken returns the host and path of each request that the proxy took since the last route
func (f *forward) taken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

// referers returns the Referer of each request that the proxy took since the last route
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

// side is one half of a shared port: a listener for the connections that sniff passes to it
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

// sniff passes each connection on the shared listener to the sealed side when its first byte starts a TLS handshake, and to the
// cleartext side otherwise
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

// peeked is a connection that reads the byte that sniff looked at first, then the rest
type peeked struct {
	net.Conn
	reader *bufio.Reader
}

func (p *peeked) Read(b []byte) (int, error) {
	return p.reader.Read(b)
}
