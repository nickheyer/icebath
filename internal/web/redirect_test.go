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
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// TestSendKeepsCredentialsOnTheirOrigin verifies that secret headers and query params are sent only on the initial origin and stripped across scheme, host, or port changes.
func TestSendKeepsCredentialsOnTheirOrigin(t *testing.T) {
	o := serve(t)
	cfg := profile(t)
	send := func() {
		t.Helper()
		_, err := Send(context.Background(), cfg, Request{URL: o.home + "/start", Query: url.Values{"apikey": {"query-secret"}, "q": {"words"}},
			Header: map[string]string{"X-Api-Key": "header-secret"}, Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range o.cases() {
		o.route(c.to, "")
		send()
		o.check(t, c, "X-Api-Key", "header-secret")
	}
	// Redirecting off-origin and back must not restore stripped credentials.
	o.route(o.other+"/bounce", o.home+"/back")
	send()
	hops := o.taken()
	if len(hops) != 3 || hops[2].path != "/back" || hops[2].header.Get("X-Api-Key") != "" || hops[2].query.Has("apikey") ||
		hops[2].referer != "" {
		t.Fatalf("unexpected hop chain after off-origin bounce: %+v", hops)
	}
}

// TestSendKeepsTheBodyOnItsOrigin verifies that 307 redirects resend the body on the same origin and abort before crossing origins.
func TestSendKeepsTheBodyOnItsOrigin(t *testing.T) {
	o := serve(t)
	cfg := profile(t)
	for _, c := range o.cases() {
		o.route(c.to, "")
		_, err := Send(context.Background(), cfg, Request{Method: http.MethodPost, URL: o.home + "/post",
			Body: map[string]string{"query": "words"}, Header: map[string]string{"X-Api-Key": "header-secret"}, Timeout: 10 * time.Second})
		hops := o.taken()
		switch {
		case c.kept && (err != nil || len(hops) != 2 || hops[1].path != "/next" || hops[1].body != `{"query":"words"}` ||
			hops[1].header.Get("X-Api-Key") != "header-secret"):
			t.Errorf("%s: same-origin body redirect got hops=%+v, err=%v", c.name, hops, err)
		case !c.kept && (!errors.Is(err, errBodyElsewhere) || len(hops) != 1):
			t.Errorf("%s: cross-origin body redirect got hops=%+v, err=%v", c.name, hops, err)
		}
	}
}

// TestClientKeepsCredentialsOnTheirOrigin verifies that Client strips Authorization headers on scheme/port changes and redacts credentials in blocked redirect errors.
func TestClientKeepsCredentialsOnTheirOrigin(t *testing.T) {
	o := serve(t)
	cfg := profile(t)
	client := Client(cfg, 10*time.Second, true)
	for _, c := range o.cases() {
		o.route(c.to, "")
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, o.home+"/start?apikey=query-secret&q=words", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer header-secret")
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		response.Body.Close()
		o.check(t, c, "Authorization", "Bearer header-secret")
	}
	if err := cfg.Set(webconfig.PrivateURLs, false); err != nil {
		t.Fatal(err)
	}
	first, err := http.NewRequest(http.MethodGet, "http://10.0.0.1/start?apikey=query-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	next, err := http.NewRequest(http.MethodGet, "http://user:pass-secret@10.0.0.1/next?apikey=query-secret#part", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = client.CheckRedirect(next, []*http.Request{first})
	blocked, ok := errors.AsType[*BlockedError](err)
	if !ok || blocked.Message != "Blocked redirect to private/internal address: http://10.0.0.1/next" {
		t.Fatalf("blocked redirect error = %v", err)
	}
}

// TestClientStopsAtTheRedirectLimit verifies that Client aborts a same-origin redirect loop after 10 requests with a non-BlockedError.
func TestClientStopsAtTheRedirectLimit(t *testing.T) {
	o := serve(t)
	cfg := profile(t)
	o.route("", "")
	response, err := Client(cfg, 10*time.Second, true).Get(o.home + "/loop")
	if response != nil {
		response.Body.Close()
	}
	hops := o.taken()
	if err == nil || len(hops) != 10 {
		t.Fatalf("redirect loop returned %v after %d requests", err, len(hops))
	}
	if _, ok := errors.AsType[*BlockedError](err); ok {
		t.Fatalf("redirect loop returned BlockedError: %v", err)
	}
}

// TestSendStopsAtTheRedirectLimit verifies that Send aborts a same-origin redirect loop after 10 requests without returning BlockedError or errBodyElsewhere.
func TestSendStopsAtTheRedirectLimit(t *testing.T) {
	o := serve(t)
	cfg := profile(t)
	o.route("", "")
	_, err := Send(context.Background(), cfg, Request{URL: o.home + "/loop", Header: map[string]string{"X-Api-Key": "header-secret"},
		Timeout: 10 * time.Second})
	hops := o.taken()
	if err == nil || len(hops) != 10 {
		t.Fatalf("send redirect loop returned %v after %d requests", err, len(hops))
	}
	if _, ok := errors.AsType[*BlockedError](err); ok || errors.Is(err, errBodyElsewhere) {
		t.Fatalf("unexpected error type for redirect loop: %v", err)
	}
	for i, hop := range hops {
		if hop.path != "/loop" || hop.header.Get("X-Api-Key") != "header-secret" {
			t.Fatalf("hop %d = %+v, want /loop with X-Api-Key", i, hop)
		}
	}
}

// TestSendChecksRedirectsOffTheOrigin verifies that Send and Configured allow same-origin loopback redirects while blocking cross-origin redirects to private addresses.
func TestSendChecksRedirectsOffTheOrigin(t *testing.T) {
	o := serve(t)
	cfg := profile(t)
	if err := cfg.Set(webconfig.PrivateURLs, false); err != nil {
		t.Fatal(err)
	}
	send := func() error {
		t.Helper()
		_, err := Send(context.Background(), cfg, Request{URL: o.home + "/start", Header: map[string]string{"X-Api-Key": "header-secret"},
			Timeout: 10 * time.Second})
		return err
	}
	o.route(o.home+"/next", "")
	if err := send(); err != nil || len(o.taken()) != 2 {
		t.Fatalf("same-origin redirect got err=%v, hops=%+v", err, o.taken())
	}
	for _, c := range o.cases() {
		if c.kept {
			continue
		}
		o.route(c.to, "")
		err := send()
		if _, ok := errors.AsType[*BlockedError](err); !ok || len(o.taken()) != 1 {
			t.Errorf("%s: cross-origin private redirect got err=%v, hops=%+v", c.name, err, o.taken())
		}
	}
	g := Configured(cfg, httpx.Transport(cfg.Getenv)).Transport.(*guarded)
	ask := func(address string, before *http.Request) (*http.Request, error) {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if before != nil {
			request.Response = &http.Response{Request: before}
		}
		response, err := g.RoundTrip(request)
		if err == nil {
			response.Body.Close()
		}
		return request, err
	}
	o.route("", "")
	first, err := ask(o.home+"/first", nil)
	if err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	away, err := ask(o.other+"/away", first)
	if _, ok := errors.AsType[*BlockedError](err); !ok {
		t.Fatalf("cross-origin hop was not blocked: %v", err)
	}
	if _, err := ask(o.home+"/back", away); err != nil {
		t.Fatalf("same-origin return hop failed: %v", err)
	}
	if taken := o.taken(); len(taken) != 2 || taken[0].path != "/first" || taken[1].path != "/back" {
		t.Fatalf("unexpected recorded hops: %+v", taken)
	}
}

// TestClientDialsAPortlessProxy verifies that Client exempts the configured proxy address (including default ports) from private-IP checks while blocking other private targets.
func TestClientDialsAPortlessProxy(t *testing.T) {
	t.Setenv(config.ManagedDirEnv, filepath.Join(t.TempDir(), "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "http_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
		"REQUEST_METHOD"} {
		t.Setenv(name, "")
	}
	cfg := profile(t)
	if err := cfg.Set(webconfig.PrivateURLs, false); err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct{ proxy, dialed, beside string }{
		{"http://127.0.0.1", "127.0.0.1:80", "127.0.0.1:8080"},
		{"https://10.0.0.7", "10.0.0.7:443", "10.0.0.7:80"},
		{"socks5://10.0.0.8", "10.0.0.8:1080", "10.0.0.8:80"},
		{"socks5h://10.0.0.8", "10.0.0.8:1080", "10.0.0.8:443"},
		{"http://[fd00::9]", "[fd00::9]:80", "[fd00::9]:443"},
		{"http://10.0.0.10:3128", "10.0.0.10:3128", "10.0.0.10:80"},
	} {
		t.Setenv("HTTP_PROXY", c.proxy)
		transport := Client(cfg, 10*time.Second, false).Transport.(*http.Transport)
		request, err := http.NewRequest(http.MethodGet, "http://site.example.test/page", nil)
		if err != nil {
			t.Fatal(err)
		}
		if via, err := transport.Proxy(request); err != nil || via == nil {
			t.Fatalf("%s: proxy lookup returned (%v, %v)", c.proxy, via, err)
		}
		_, err = transport.DialContext(ended, "tcp", c.dialed)
		if _, blocked := errors.AsType[*BlockedError](err); blocked || !errors.Is(err, context.Canceled) {
			t.Errorf("%s: proxy dial %s returned %v, want context.Canceled", c.proxy, c.dialed, err)
		}
		_, err = transport.DialContext(ended, "tcp", c.beside)
		if _, blocked := errors.AsType[*BlockedError](err); !blocked {
			t.Errorf("%s: non-proxy private dial %s returned %v, want BlockedError", c.proxy, c.beside, err)
		}
	}
}

// TestProxyAddressIsWhatGoDials verifies that proxyAddress matches the host:port string Go's Transport dials (including default ports, IPv6 brackets, and IDNA hosts).
func TestProxyAddressIsWhatGoDials(t *testing.T) {
	stop := errors.New("stop dial")
	for _, raw := range []string{"http://proxy.example.test", "https://proxy.example.test", "socks5://proxy.example.test",
		"socks5h://proxy.example.test", "http://proxy.example.test:3128", "http://PROXY.Example.TEST", "http://[fd00::9]",
		"http://[fd00::9]:3128", "http://прокси.example.test", "https://Прокси.example.test:8443", "http://10.0.0.7"} {
		via, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		dialed := make(chan string, 1)
		transport := &http.Transport{Proxy: http.ProxyURL(via), DialContext: func(_ context.Context, _, address string) (net.Conn, error) {
			select {
			case dialed <- address:
			default:
			}
			return nil, stop
		}}
		response, err := (&http.Client{Transport: transport}).Get("http://site.example.test/page")
		if response != nil {
			response.Body.Close()
		}
		if !errors.Is(err, stop) {
			t.Fatalf("%s: Get returned %v, want stop", raw, err)
		}
		if want := strings.ToLower(<-dialed); proxyAddress(via) != want {
			t.Errorf("%s: proxyAddress = %q, want %q", raw, proxyAddress(via), want)
		}
	}
}

// profile creates a test config with PrivateURLs enabled.
func profile(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: webconfig.Key, Title: "Web", Settings: []config.Setting{
		{Key: webconfig.PrivateURLs, Title: "Private addresses", Default: true},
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

// hop records a single request received by the test server.
type hop struct {
	secure                    bool
	host, path, referer, body string
	header                    http.Header
	query                     url.Values
}

// redirect describes a redirect target and whether credentials should remain attached.
type redirect struct {
	name, to string
	kept     bool
}

// origins serves plain HTTP, TLS on the same port, IPv4-mapped IPv6, and a second port for redirect tests.
type origins struct {
	home, secure, mapped, other string

	mu       sync.Mutex
	to, back string
	hops     []hop
}

// serve starts the multi-origin test server and sets SSL_CERT_FILE for its certificate.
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

// cases returns same-origin and cross-scheme/host/port redirect test cases.
func (o *origins) cases() []redirect {
	return []redirect{
		{"same origin", o.home + "/next", true},
		{"scheme", o.secure + "/next", false},
		{"host", o.mapped + "/next", false},
		{"port", o.other + "/next", false},
	}
}

// route configures redirect targets and resets recorded hops.
func (o *origins) route(to, back string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.to, o.back, o.hops = to, back, nil
}

// taken returns a copy of recorded hops.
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
	o.hops = append(o.hops, hop{secure: r.TLS != nil, host: r.Host, path: r.URL.Path, referer: r.Referer(), body: string(body),
		header: r.Header.Clone(), query: r.URL.Query()})
	to, back := o.to, o.back
	o.mu.Unlock()
	switch r.URL.Path {
	case "/start":
		http.Redirect(w, r, to+"?"+r.URL.RawQuery, http.StatusFound)
	case "/bounce":
		http.Redirect(w, r, back+"?"+r.URL.RawQuery, http.StatusFound)
	case "/post":
		http.Redirect(w, r, to, http.StatusTemporaryRedirect)
	case "/loop":
		http.Redirect(w, r, "/loop", http.StatusFound)
	default:
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}
}

// check asserts that the initial request sent secrets and the redirected hop retained or stripped them per c.kept.
func (o *origins) check(t *testing.T, c redirect, name, value string) {
	t.Helper()
	hops := o.taken()
	if len(hops) != 2 {
		t.Fatalf("%s: recorded %d hops: %+v", c.name, len(hops), hops)
	}
	first, next := hops[0], hops[1]
	if first.path != "/start" || first.header.Get(name) != value || first.query.Get("apikey") != "query-secret" {
		t.Fatalf("%s: unexpected first hop: %+v", c.name, first)
	}
	to, err := url.Parse(c.to)
	if err != nil {
		t.Fatal(err)
	}
	if next.path != "/next" || next.host != to.Host || next.secure != (to.Scheme == "https") || next.query.Get("q") != "words" {
		t.Fatalf("%s: unexpected redirect hop: %+v", c.name, next)
	}
	if c.kept && (next.header.Get(name) != value || next.query.Get("apikey") != "query-secret") {
		t.Errorf("%s: same-origin redirect dropped credentials: %+v", c.name, next)
	}
	if !c.kept && (next.header.Get(name) != "" || next.query.Has("apikey") || next.referer != "") {
		t.Errorf("%s: cross-origin redirect leaked credentials: %+v", c.name, next)
	}
}

// side is a net.Listener fed by sniff for plaintext or TLS connections.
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

// sniff routes incoming connections on shared to sealed (TLS) or cleartext based on the first byte.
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

// peeked replays the peeked first byte before reading from the underlying connection.
type peeked struct {
	net.Conn
	reader *bufio.Reader
}

func (p *peeked) Read(b []byte) (int, error) {
	return p.reader.Read(b)
}
