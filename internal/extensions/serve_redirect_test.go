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

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Test request headers: credentials, custom vendor header, and standard request-metadata headers.
var given = map[string]string{"Authorization": "Bearer ext-token-a", "Cookie": "sid=ext-a", "X-Api-Key": "key-a", "X-Vendor": "vendor-a",
	"Accept": "application/json", "Range": "bytes=0-9", "User-Agent": "extension-a"}

// staying headers stay on the initial origin only; travelling headers persist across redirects.
var (
	staying    = []string{"Authorization", "Cookie", "X-Api-Key", "X-Vendor"}
	travelling = []string{"Accept", "Range", "User-Agent"}
)

// taken records one HTTP request received by a test server.
type taken struct {
	secure                    bool
	host, path, referer, body string
	header                    http.Header
	query                     url.Values
}

// redirect defines a redirect destination and whether initial credentials may follow it.
type redirect struct {
	name, to string
	kept     bool
}

// servers runs local HTTP/HTTPS test listeners across multiple origins:
// home (HTTP), mapped (IPv4-mapped IPv6), other (second HTTP port), and secure (HTTPS).
// /start returns 302 to `to` preserving query params; /post returns 307 to `to`; /bounce returns 302 to `back` preserving query params.
type servers struct {
	home, mapped, other, secure string

	mu       sync.Mutex
	to, back string
	took     []taken
}

// listen starts the test servers and sets SSL_CERT_FILE to trust the test TLS certificate.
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

// route configures redirect targets for /start, /post, and /bounce and clears recorded requests.
func (s *servers) route(to, back string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.to, s.back, s.took = to, back, nil
}

// hops returns all requests recorded since the last route call.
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

// fetcher creates a test guest allowed to access loopback addresses and configures the profile to permit private URLs.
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

// lost returns the first header in names missing or altered on hop relative to given.
func lost(hop taken, names []string) string {
	for _, name := range names {
		if hop.header.Get(name) != given[name] {
			return name
		}
	}
	return ""
}

// leaked returns the first header in names unexpectedly present on hop.
func leaked(hop taken, names []string) string {
	for _, name := range names {
		if hop.header.Get(name) != "" {
			return name
		}
	}
	return ""
}

// TestFetchKeepsCredentialsOnTheirOrigin verifies that credential headers, query params, and Referer are preserved on same-origin redirects
// and stripped when redirecting to a different host, port, or scheme.
func TestFetchKeepsCredentialsOnTheirOrigin(t *testing.T) {
	s := listen(t)
	g, cfg := fetcher(t)
	for _, c := range s.cases() {
		s.route(c.to, "")
		answer, err := g.fetch(context.Background(), cfg, &protocolv1.Fetch{Url: s.home + "/start?key=query-a&q=words", Headers: given})
		if err != nil || answer.GetStatus() != http.StatusOK {
			t.Fatalf("%s: fetch returned %v: %v", c.name, answer, err)
		}
		hops := s.hops()
		if len(hops) != 2 {
			t.Fatalf("%s: expected 2 requests, got %+v", c.name, hops)
		}
		first, next := hops[0], hops[1]
		if name := lost(first, append(slices.Clone(staying), travelling...)); name != "" || first.query.Get("key") != "query-a" {
			t.Fatalf("%s: initial request missing %s: %+v", c.name, name, first)
		}
		to, err := url.Parse(c.to)
		if err != nil {
			t.Fatal(err)
		}
		if next.path != "/next" || next.host != to.Host || next.secure != (to.Scheme == "https") || next.query.Get("q") != "words" {
			t.Fatalf("%s: unexpected redirect request %+v", c.name, next)
		}
		if name := lost(next, travelling); name != "" {
			t.Errorf("%s: redirect dropped standard request header %s", c.name, name)
		}
		if c.kept && (lost(next, staying) != "" || next.query.Get("key") != "query-a" || !strings.Contains(next.referer, "key=query-a")) {
			t.Errorf("%s: same-origin redirect dropped credential: %+v", c.name, next)
		}
		if !c.kept && (leaked(next, staying) != "" || next.query.Has("key") || next.referer != "") {
			t.Errorf("%s: cross-origin redirect leaked credential: %+v", c.name, next)
		}
	}
}

// TestFetchAnswersWithTheRedirectOfABody verifies that 307 redirects replay the body on same-origin redirects
// and return the 307 response directly on cross-origin redirects without re-sending the body.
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
			t.Errorf("%s: fetch failed: %v", c.name, err)
		case len(hops) == 0 || hops[0].body != form:
			t.Errorf("%s: initial request got %+v", c.name, hops)
		case c.kept && (answer.GetStatus() != http.StatusOK || len(hops) != 2 || hops[1].body != form || lost(hops[1], staying) != ""):
			t.Errorf("%s: same-origin 307 redirect got hops=%+v status=%d", c.name, hops, answer.GetStatus())
		case !c.kept && (answer.GetStatus() != http.StatusTemporaryRedirect || len(hops) != 1):
			t.Errorf("%s: cross-origin 307 redirect got hops=%+v status=%d", c.name, hops, answer.GetStatus())
		}
	}
}

// TestFetchNeverBringsCredentialsBack verifies that redirecting off-origin and bouncing back to the original origin keeps credentials stripped.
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
		t.Fatalf("expected 3 hops ending at /back, got %+v", hops)
	}
	back := hops[2]
	if leaked(back, staying) != "" || back.query.Has("key") || back.referer != "" || back.query.Get("q") != "words" {
		t.Errorf("bounce back to original origin leaked credentials: %+v", back)
	}
}

// TestFetchDropsTheUserInfoOffTheOrigin verifies that URL userinfo sets Basic auth on the initial request
// and is omitted on cross-origin redirects even if the redirect target includes userinfo.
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
		t.Fatalf("expected 2 hops, got %+v", hops)
	}
	if got, want := hops[0].header.Get("Authorization"), "Basic "+base64.StdEncoding.EncodeToString([]byte("user-a:pass-a")); got != want {
		t.Errorf("initial request Authorization = %q, want %q", got, want)
	}
	if got := hops[1].header.Get("Authorization"); got != "" {
		t.Errorf("cross-origin redirect Authorization = %q, want empty", got)
	}
}

// TestFetchChecksTheGrantOnEachRedirect verifies that redirecting to an ungranted host is denied before sending the request.
func TestFetchChecksTheGrantOnEachRedirect(t *testing.T) {
	s := listen(t)
	g, cfg := fetcher(t)
	s.route(strings.Replace(s.other, "127.0.0.1", "localhost", 1)+"/next", "")
	_, err := g.fetch(context.Background(), cfg, &protocolv1.Fetch{Url: s.home + "/start", Headers: given})
	if refused, ok := errors.AsType[*wire.Error](err); !ok || refused.Code != protocolv1.Code_CODE_DENIED {
		t.Fatalf("expected CODE_DENIED for ungranted redirect host, got %v", err)
	}
	if hops := s.hops(); len(hops) != 1 {
		t.Errorf("expected 1 request before denied redirect, got %+v", hops)
	}
}
