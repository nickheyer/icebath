package extensions

import (
	"context"
	"encoding/base64"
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

	"github.com/nickheyer/icebath/v2/internal/config"
	webconfig "github.com/nickheyer/icebath/v2/internal/web/config"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// given are the headers the extension sets on its request: its credentials, a vendor header and the headers that describe the request
var given = map[string]string{"Authorization": "Bearer ext-token-a", "Cookie": "sid=ext-a", "X-Api-Key": "key-a", "X-Vendor": "vendor-a",
	"Accept": "application/json", "Range": "bytes=0-9", "User-Agent": "extension-a"}

// staying lists the given headers that only the first origin gets, and travelling lists the given headers that every hop keeps
var (
	staying    = []string{"Authorization", "Cookie", "X-Api-Key", "X-Vendor"}
	travelling = []string{"Accept", "Range", "User-Agent"}
)

// taken is one request that a test server took
type taken struct {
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

// servers serves one handler at four addresses on loopback. home is plain HTTP, mapped is the home port under its IPv4-mapped IPv6 host,
// other is plain HTTP on a second port and secure is TLS on a third port. /start answers 302 with the address in to and passes the query
// along, /post answers 307 with the address in to, so the body goes again, and /bounce answers 302 with the address in back and passes
// the query along
type servers struct {
	home, mapped, other, secure string

	mu       sync.Mutex
	to, back string
	took     []taken
}

// listen starts the test servers and trusts their TLS certificate through SSL_CERT_FILE, which the profile environment reads
func listen(t *testing.T) *servers {
	t.Helper()
	s := &servers{}
	home := httptest.NewServer(s)
	t.Cleanup(home.Close)
	other := httptest.NewServer(s)
	t.Cleanup(other.Close)
	secure := httptest.NewTLSServer(s)
	t.Cleanup(secure.Close)
	authority := filepath.Join(t.TempDir(), "authority.pem")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secure.Certificate().Raw})
	if err := os.WriteFile(authority, certificate, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", authority)
	_, port, err := net.SplitHostPort(home.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s.home, s.other, s.secure = home.URL, other.URL, secure.URL
	s.mapped = "http://" + net.JoinHostPort("::ffff:127.0.0.1", port)
	return s
}

// cases returns a redirect on the same origin and one redirect for each change of host, port, and scheme with port
func (s *servers) cases() []redirect {
	return []redirect{
		{"same origin", s.home + "/next", true},
		{"host", s.mapped + "/next", false},
		{"port", s.other + "/next", false},
		{"scheme and port", s.secure + "/next", false},
	}
}

// route sets where /start, /post and /bounce redirect, and forgets the requests taken so far
func (s *servers) route(to, back string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.to, s.back, s.took = to, back, nil
}

// hops returns the requests that the servers took since the last route
func (s *servers) hops() []taken {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.took)
}

func (s *servers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.took = append(s.took, taken{secure: r.TLS != nil, host: r.Host, path: r.URL.Path, referer: r.Referer(), body: string(body),
		header: r.Header.Clone(), query: r.URL.Query()})
	to, back := s.to, s.back
	s.mu.Unlock()
	switch r.URL.Path {
	case "/start":
		http.Redirect(w, r, to+"?"+r.URL.RawQuery, http.StatusFound)
	case "/post":
		http.Redirect(w, r, to, http.StatusTemporaryRedirect)
	case "/bounce":
		http.Redirect(w, r, back+"?"+r.URL.RawQuery, http.StatusFound)
	default:
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "{}")
	}
}

// fetcher returns an extension guest with a manifest that grants the loopback host in both spellings, and settings for the default
// profile that allow private addresses, which the web client reads
func fetcher(t *testing.T) (*Guest, *config.Config) {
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
	g := &Guest{extension: &Extension{Name: "ext-a", Manifest: &Manifest{Grants: Grants{Net: words{"127.0.0.1", "::ffff:127.0.0.1"}}}}}
	return g, cfg
}

// lost returns the first name in names that the request lost or changed from the given headers, and an empty string when the request
// has every name in names unchanged
func lost(hop taken, names []string) string {
	for _, name := range names {
		if hop.header.Get(name) != given[name] {
			return name
		}
	}
	return ""
}

// leaked returns the first name in names that the request sent, and an empty string when every name in names is absent
func leaked(hop taken, names []string) string {
	for _, name := range names {
		if hop.header.Get(name) != "" {
			return name
		}
	}
	return ""
}

// TestFetchKeepsCredentialsOnTheirOrigin checks that an extension request sends its credential headers and its credential query
// parameter to the first address and to a redirect on the same origin, and that a redirect to another host, port or scheme loses them
// and the Referer, but keeps the headers that describe the request and the plain query parameter
func TestFetchKeepsCredentialsOnTheirOrigin(t *testing.T) {
	s := listen(t)
	g, cfg := fetcher(t)
	for _, c := range s.cases() {
		s.route(c.to, "")
		answer, err := g.fetch(context.Background(), cfg, &protocolv1.Fetch{Url: s.home + "/start?key=query-a&q=words", Headers: given})
		if err != nil || answer.GetStatus() != http.StatusOK {
			t.Fatalf("%s: the fetch answered %v: %v", c.name, answer, err)
		}
		hops := s.hops()
		if len(hops) != 2 {
			t.Fatalf("%s: the servers took %+v", c.name, hops)
		}
		first, next := hops[0], hops[1]
		if name := lost(first, append(slices.Clone(staying), travelling...)); name != "" || first.query.Get("key") != "query-a" {
			t.Fatalf("%s: the first request came without %s: %+v", c.name, name, first)
		}
		to, err := url.Parse(c.to)
		if err != nil {
			t.Fatal(err)
		}
		if next.path != "/next" || next.host != to.Host || next.secure != (to.Scheme == "https") || next.query.Get("q") != "words" {
			t.Fatalf("%s: the redirect came in the form %+v", c.name, next)
		}
		if name := lost(next, travelling); name != "" {
			t.Errorf("%s: the redirect lost the header %s, which describes the request", c.name, name)
		}
		if c.kept && (lost(next, staying) != "" || next.query.Get("key") != "query-a" || !strings.Contains(next.referer, "key=query-a")) {
			t.Errorf("%s: a redirect on the same origin lost a credential: %+v", c.name, next)
		}
		if !c.kept && (leaked(next, staying) != "" || next.query.Has("key") || next.referer != "") {
			t.Errorf("%s: a redirect to another origin got a credential: %+v", c.name, next)
		}
	}
}

// TestFetchAnswersWithTheRedirectOfABody checks that a 307 sends the request body again on the same origin, and that a 307 to another
// host, port or scheme sends nothing and becomes the answer that the extension gets
func TestFetchAnswersWithTheRedirectOfABody(t *testing.T) {
	const form = "client_secret=secret-a"
	s := listen(t)
	g, cfg := fetcher(t)
	for _, c := range s.cases() {
		s.route(c.to, "")
		answer, err := g.fetch(context.Background(), cfg, &protocolv1.Fetch{Method: http.MethodPost, Url: s.home + "/post", Headers: given,
			Body: []byte(form)})
		hops := s.hops()
		switch {
		case err != nil:
			t.Errorf("%s: the fetch failed: %v", c.name, err)
		case len(hops) == 0 || hops[0].body != form:
			t.Errorf("%s: the first address got %+v", c.name, hops)
		case c.kept && (answer.GetStatus() != http.StatusOK || len(hops) != 2 || hops[1].body != form || lost(hops[1], staying) != ""):
			t.Errorf("%s: the form redirected on the same origin came to %+v with the answer %d", c.name, hops, answer.GetStatus())
		case !c.kept && (answer.GetStatus() != http.StatusTemporaryRedirect || len(hops) != 1):
			t.Errorf("%s: the form redirected to another origin came to %+v with the answer %d", c.name, hops, answer.GetStatus())
		}
	}
}

// TestFetchNeverBringsCredentialsBack checks that a chain that leaves the origin and then returns to it stays without credentials
func TestFetchNeverBringsCredentialsBack(t *testing.T) {
	s := listen(t)
	g, cfg := fetcher(t)
	s.route(s.other+"/bounce", s.home+"/back")
	request := &protocolv1.Fetch{Url: s.home + "/start?key=query-a&q=words", Headers: given}
	if _, err := g.fetch(context.Background(), cfg, request); err != nil {
		t.Fatal(err)
	}
	hops := s.hops()
	if len(hops) != 3 || hops[2].path != "/back" {
		t.Fatalf("the servers took %+v", hops)
	}
	back := hops[2]
	if leaked(back, staying) != "" || back.query.Has("key") || back.referer != "" || back.query.Get("q") != "words" {
		t.Errorf("a chain back to the first origin came in the form %+v", back)
	}
}

// TestFetchDropsTheUserInfoOffTheOrigin checks that the user info in the extension address signs the first request, and that a redirect
// to another origin that repeats the user info goes there without it
func TestFetchDropsTheUserInfoOffTheOrigin(t *testing.T) {
	s := listen(t)
	g, cfg := fetcher(t)
	other, err := url.Parse(s.other)
	if err != nil {
		t.Fatal(err)
	}
	s.route("http://user-a:pass-a@"+other.Host+"/next", "")
	address := strings.Replace(s.home, "http://", "http://user-a:pass-a@", 1) + "/start?q=words"
	request := &protocolv1.Fetch{Url: address, Headers: map[string]string{"Accept": "application/json"}}
	if _, err := g.fetch(context.Background(), cfg, request); err != nil {
		t.Fatal(err)
	}
	hops := s.hops()
	if len(hops) != 2 || hops[1].host != other.Host {
		t.Fatalf("the servers took %+v", hops)
	}
	if got, want := hops[0].header.Get("Authorization"), "Basic "+base64.StdEncoding.EncodeToString([]byte("user-a:pass-a")); got != want {
		t.Errorf("the first address got Authorization = %q, want %q", got, want)
	}
	if got := hops[1].header.Get("Authorization"); got != "" {
		t.Errorf("the other origin got Authorization = %q", got)
	}
}

// TestFetchChecksTheGrantOnEachRedirect checks that a redirect to a host that the manifest does not grant is refused before any request
// goes there
func TestFetchChecksTheGrantOnEachRedirect(t *testing.T) {
	s := listen(t)
	g, cfg := fetcher(t)
	s.route(strings.Replace(s.other, "127.0.0.1", "localhost", 1)+"/next", "")
	_, err := g.fetch(context.Background(), cfg, &protocolv1.Fetch{Url: s.home + "/start", Headers: given})
	if refused, ok := errors.AsType[*wire.Error](err); !ok || refused.Code != protocolv1.Code_CODE_DENIED {
		t.Fatalf("a redirect to a host outside the grants ended with %v", err)
	}
	if hops := s.hops(); len(hops) != 1 {
		t.Errorf("the servers took %+v", hops)
	}
}
