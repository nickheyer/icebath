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

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// TestSendKeepsCredentialsOnTheirOrigin checks that a call sends its secret header and secret query parameter to the first URL and to a
// redirect on the same origin, and that a redirect to another scheme, host or port gets neither, and no Referer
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
	// A chain that leaves the origin and then returns to it stays without credentials
	o.route(o.other+"/bounce", o.home+"/back")
	send()
	hops := o.taken()
	if len(hops) != 3 || hops[2].path != "/back" || hops[2].header.Get("X-Api-Key") != "" || hops[2].query.Has("apikey") ||
		hops[2].referer != "" {
		t.Fatalf("a chain back to the first origin took %+v", hops)
	}
}

// TestSendKeepsTheBodyOnItsOrigin checks that a 307 redirect sends the request body again on the same origin, and that Send stops before
// a redirect would send it to another scheme, host or port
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
			t.Errorf("%s: the body on the same origin came to %+v: %v", c.name, hops, err)
		case !c.kept && (!errors.Is(err, errBodyElsewhere) || len(hops) != 1):
			t.Errorf("%s: the body bound for another origin came to %+v: %v", c.name, hops, err)
		}
	}
}

// TestClientKeepsCredentialsOnTheirOrigin checks the same rule on Client, where Go by default keeps an Authorization header across a
// change of scheme or port on one host, and checks that a refused redirect message leaves out every credential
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
		t.Fatalf("a refused redirect says %v", err)
	}
}

// TestClientStopsAtTheRedirectLimit checks that Client follows a redirect loop on one origin for 10 requests and then stops with an error
// that is not a BlockedError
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
		t.Fatalf("a redirect loop ended with %v after %d requests", err, len(hops))
	}
	if _, ok := errors.AsType[*BlockedError](err); ok {
		t.Fatalf("a redirect loop was refused as a blocked address: %v", err)
	}
}

// TestSendStopsAtTheRedirectLimit checks that Send follows a redirect loop on one origin for 10 requests and then stops with an error
// that is neither a BlockedError nor the body refusal
func TestSendStopsAtTheRedirectLimit(t *testing.T) {
	o := serve(t)
	cfg := profile(t)
	o.route("", "")
	_, err := Send(context.Background(), cfg, Request{URL: o.home + "/loop", Header: map[string]string{"X-Api-Key": "header-secret"},
		Timeout: 10 * time.Second})
	hops := o.taken()
	if err == nil || len(hops) != 10 {
		t.Fatalf("a redirect loop ended with %v after %d requests", err, len(hops))
	}
	if _, ok := errors.AsType[*BlockedError](err); ok || errors.Is(err, errBodyElsewhere) {
		t.Fatalf("a redirect loop was refused for another reason: %v", err)
	}
	for i, hop := range hops {
		if hop.path != "/loop" || hop.header.Get("X-Api-Key") != "header-secret" {
			t.Fatalf("request %d of the loop came in the form %+v", i, hop)
		}
	}
}

// TestSendChecksRedirectsOffTheOrigin checks Send with private addresses refused and the first address on loopback. A redirect on the
// first origin is followed, and a redirect to another scheme, host or port on loopback never gets a request. Through the Configured
// transport, a hop to another origin cannot connect to a private address, and a hop back on the first origin goes through again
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
		t.Fatalf("a redirect on the first origin ended with %v after %+v", err, o.taken())
	}
	for _, c := range o.cases() {
		if c.kept {
			continue
		}
		o.route(c.to, "")
		err := send()
		if _, ok := errors.AsType[*BlockedError](err); !ok || len(o.taken()) != 1 {
			t.Errorf("%s: a redirect into a private network ended with %v after %+v", c.name, err, o.taken())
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
		t.Fatalf("the first request failed: %v", err)
	}
	away, err := ask(o.other+"/away", first)
	if _, ok := errors.AsType[*BlockedError](err); !ok {
		t.Fatalf("a hop to another origin connected to a private address: %v", err)
	}
	if _, err := ask(o.home+"/back", away); err != nil {
		t.Fatalf("a hop back on the first origin failed: %v", err)
	}
	if taken := o.taken(); len(taken) != 2 || taken[0].path != "/first" || taken[1].path != "/back" {
		t.Fatalf("the servers took %+v", taken)
	}
}

// TestClientDialsAPortlessProxy checks Client with private addresses refused and a profile proxy on a private or loopback address, written
// with and without a port. Client dials the address that Go's transport dials for the proxy, the default port of the proxy scheme when
// none is written, without the address check, and it still checks every other address on the proxy's host. Each dial runs with a context
// that has ended, so a dial that passes the check stops before it connects, and an address that the check refuses stops with a
// BlockedError first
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
			t.Fatalf("%s: the request goes through %v, %v", c.proxy, via, err)
		}
		_, err = transport.DialContext(ended, "tcp", c.dialed)
		if _, blocked := errors.AsType[*BlockedError](err); blocked || !errors.Is(err, context.Canceled) {
			t.Errorf("%s: the dial of the proxy at %s gave %v", c.proxy, c.dialed, err)
		}
		_, err = transport.DialContext(ended, "tcp", c.beside)
		if _, blocked := errors.AsType[*BlockedError](err); !blocked {
			t.Errorf("%s: the dial of %s beside the proxy gave %v", c.proxy, c.beside, err)
		}
	}
}

// TestProxyAddressIsWhatGoDials checks proxyAddress against the address that Go's transport dials for each proxy: the port written or the
// default port of the scheme, an IPv6 host in brackets, and a host in capitals or with letters outside ASCII. The dial stops at once, so
// nothing reaches the network
func TestProxyAddressIsWhatGoDials(t *testing.T) {
	stop := errors.New("the dial stops here")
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
			t.Fatalf("%s: the request ended with %v", raw, err)
		}
		if want := strings.ToLower(<-dialed); proxyAddress(via) != want {
			t.Errorf("%s: proxyAddress gives %q, and Go dials %q", raw, proxyAddress(via), want)
		}
	}
}

// profile returns settings for the default profile with the web settings that Client reads. Private addresses are allowed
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

// hop is one request that a test server took
type hop struct {
	secure                    bool
	host, path, referer, body string
	header                    http.Header
	query                     url.Values
}

// redirect is one redirect target, and whether the first request's credentials may follow it
type redirect struct {
	name, to string
	kept     bool
}

// origins serves one handler at four addresses on loopback. home is plain HTTP, secure is TLS on the same port, mapped is the home port
// under its IPv4-mapped IPv6 host, and other is plain HTTP on a second port. /start redirects to the address in to, /bounce redirects to
// the address in back, and both pass the query along. /post answers 307 with the address in to, so the body goes again, and /loop
// redirects to itself
type origins struct {
	home, secure, mapped, other string

	mu       sync.Mutex
	to, back string
	hops     []hop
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

// cases returns a redirect on the same origin and one redirect for each change of scheme, host and port
func (o *origins) cases() []redirect {
	return []redirect{
		{"same origin", o.home + "/next", true},
		{"scheme", o.secure + "/next", false},
		{"host", o.mapped + "/next", false},
		{"port", o.other + "/next", false},
	}
}

// route sets where /start and /bounce redirect, and forgets the requests taken so far
func (o *origins) route(to, back string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.to, o.back, o.hops = to, back, nil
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

// check compares the two requests from the last call with the rule for the redirect: the first request has the secret header and the
// secret query parameter, and the next request has both only on the same origin. The plain query parameter always goes along
func (o *origins) check(t *testing.T, c redirect, name, value string) {
	t.Helper()
	hops := o.taken()
	if len(hops) != 2 {
		t.Fatalf("%s: the servers took %+v", c.name, hops)
	}
	first, next := hops[0], hops[1]
	if first.path != "/start" || first.header.Get(name) != value || first.query.Get("apikey") != "query-secret" {
		t.Fatalf("%s: the first request came in the form %+v", c.name, first)
	}
	to, err := url.Parse(c.to)
	if err != nil {
		t.Fatal(err)
	}
	if next.path != "/next" || next.host != to.Host || next.secure != (to.Scheme == "https") || next.query.Get("q") != "words" {
		t.Fatalf("%s: the redirect came in the form %+v", c.name, next)
	}
	if c.kept && (next.header.Get(name) != value || next.query.Get("apikey") != "query-secret") {
		t.Errorf("%s: a redirect on the same origin lost its credentials: %+v", c.name, next)
	}
	if !c.kept && (next.header.Get(name) != "" || next.query.Has("apikey") || next.referer != "") {
		t.Errorf("%s: a redirect to another origin got a credential: %+v", c.name, next)
	}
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
