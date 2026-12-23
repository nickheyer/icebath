package tools

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	camofoxconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox/config"
)

// TestRequestsKeepTheKeyOnTheCamofoxOrigin checks that same-origin redirects preserve the API key
// while cross-origin redirects drop Authorization and Referer.
func TestRequestsKeepTheKeyOnTheCamofoxOrigin(t *testing.T) {
	o := listen(t)
	s := &scope{ctx: context.Background(), cfg: camofoxAt(t, o.home)}
	for _, c := range o.cases() {
		for _, status := range redirects {
			o.route(status, c.to+"/next")
			if _, err := s.get("/tabs", url.Values{"userId": {"user-a"}}, 5); err != nil {
				t.Fatalf("%s, %d: %v", c.name, status, err)
			}
			visits := o.taken()
			if len(visits) != 2 {
				t.Fatalf("%s, %d: got %d requests, want 2: %+v", c.name, status, len(visits), visits)
			}
			first, next := visits[0], visits[1]
			if first.path != "/tabs" || first.auth != "Bearer key-secret" || first.query != "userId=user-a" {
				t.Fatalf("%s, %d: unexpected first request %+v", c.name, status, first)
			}
			if next.path != "/next" || next.host != hostOf(t, c.to) || next.method != http.MethodGet {
				t.Fatalf("%s, %d: unexpected redirect request %+v", c.name, status, next)
			}
			if c.kept && next.auth != "Bearer key-secret" {
				t.Errorf("%s, %d: same-origin redirect dropped Authorization header: %+v", c.name, status, next)
			}
			if !c.kept && (next.auth != "" || next.referer != "") {
				t.Errorf("%s, %d: cross-origin redirect leaked credentials: %+v", c.name, status, next)
			}
		}
	}
}

// TestTheBodyStaysOnTheCamofoxOrigin verifies POST redirect handling: 307/308 resend on the same origin
// and fail on cross-origin without leaking query params; 301/302/303 downgrade to GET.
func TestTheBodyStaysOnTheCamofoxOrigin(t *testing.T) {
	o := listen(t)
	s := &scope{ctx: context.Background(), cfg: camofoxAt(t, o.home)}
	const sent = `{"url":"https://page.example.test/","userId":"user-a"}`
	for _, c := range o.cases() {
		for _, status := range redirects {
			o.route(status, c.to+"/next?token=redirect-secret")
			_, err := s.post("/tabs", map[string]any{"userId": "user-a", "url": "https://page.example.test/"}, 5)
			visits := o.taken()
			resent := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
			if len(visits) == 0 || visits[0].method != http.MethodPost || visits[0].body != sent || visits[0].auth != "Bearer key-secret" {
				t.Fatalf("%s, %d: unexpected initial POST request %+v", c.name, status, visits)
			}
			if !c.kept && resent {
				failure, ok := errors.AsType[*httpError](err)
				if !ok || failure.status != status || len(visits) != 1 {
					t.Errorf("%s, %d: cross-origin 307/308 POST got err=%v, visits=%+v; want *httpError after 1 request", c.name, status, err, visits)
					continue
				}
				if !strings.Contains(failure.text, "redirecting to "+c.to+"/next,") || strings.Contains(failure.text, "redirect-secret") ||
					!strings.Contains(failure.text, "${ICEBATH_TEST_CAMOFOX}/tabs") || strings.Contains(failure.text, o.home+"/") {
					t.Errorf("%s, %d: unexpected refused redirect error %q", c.name, status, failure.text)
				}
				continue
			}
			if err != nil || len(visits) != 2 {
				t.Errorf("%s, %d: unexpected redirect result err=%v, visits=%+v", c.name, status, err, visits)
				continue
			}
			next := visits[1]
			switch {
			case resent && (next.method != http.MethodPost || next.body != sent || next.auth != "Bearer key-secret"):
				t.Errorf("%s, %d: same-origin 307/308 redirect altered POST request: %+v", c.name, status, next)
			case !resent && (next.method != http.MethodGet || next.body != ""):
				t.Errorf("%s, %d: 301/302/303 redirect did not downgrade to GET: %+v", c.name, status, next)
			case !resent && !c.kept && (next.auth != "" || next.referer != ""):
				t.Errorf("%s, %d: cross-origin redirect leaked credentials: %+v", c.name, status, next)
			}
		}
	}
}

// TestDirectCallsRefuseRedirects checks that direct requests fail with *httpError on any redirect
// and that missing Location headers return *httpError.
func TestDirectCallsRefuseRedirects(t *testing.T) {
	o := listen(t)
	s := &scope{ctx: context.Background(), cfg: camofoxAt(t, o.home)}
	for _, c := range o.cases() {
		for _, status := range redirects {
			o.route(status, c.to+"/next")
			_, err := s.request(http.MethodPost, "/tabs", 5, nil, map[string]any{"expression": "secret-script"}, true)
			failure, ok := errors.AsType[*httpError](err)
			if visits := o.taken(); !ok || failure.status != status || len(visits) != 1 || visits[0].auth != "Bearer key-secret" {
				t.Errorf("%s, %d: direct call got err=%v, visits=%+v; want *httpError after 1 request", c.name, status, err, visits)
			}
		}
	}
	o.route(http.StatusFound, "")
	_, err := s.get("/moved", nil, 5)
	failure, ok := errors.AsType[*httpError](err)
	if !ok || failure.status != http.StatusFound || !strings.Contains(failure.text, "without a redirect address") {
		t.Errorf("redirect without Location got %v, want *httpError", err)
	}
}

// TestARedirectLoopIsNotAConnectionFailure checks that redirect loops do not produce *connectionError,
// unlike unreachable ports.
func TestARedirectLoopIsNotAConnectionFailure(t *testing.T) {
	o := listen(t)
	s := &scope{ctx: context.Background(), cfg: camofoxAt(t, o.home)}
	o.route(0, "")
	_, err := s.get("/loop", nil, 5)
	if visits := o.taken(); err == nil || len(visits) != 10 {
		t.Fatalf("redirect loop got err=%v after %d requests, want error after 10 requests", err, len(visits))
	}
	if _, ok := errors.AsType[*connectionError](err); ok {
		t.Fatalf("redirect loop unexpectedly wrapped as connectionError: %v", err)
	}
	gone, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := gone.Addr().String()
	gone.Close()
	s = &scope{ctx: context.Background(), cfg: camofoxAt(t, "http://"+at)}
	_, err = s.get("/tabs", nil, 2)
	if _, ok := errors.AsType[*connectionError](err); !ok {
		t.Fatalf("closed port request got %v, want *connectionError", err)
	}
}

// TestOnlyAnUnansweredRequestIsAConnectionFailure checks unanswered across request lifecycle stages.
func TestOnlyAnUnansweredRequestIsAConnectionFailure(t *testing.T) {
	refused := &url.Error{Op: "Get", URL: "http://camofox.test/tabs", Err: errors.New("connection refused")}
	late := &url.Error{Op: "Get", URL: "http://camofox.test/tabs", Err: lapse{}}
	canceled := &url.Error{Op: "Get", URL: "http://camofox.test/tabs", Err: context.Canceled}
	for _, c := range []struct {
		name       string
		err        error
		stage      int32
		connection bool
	}{
		{"refused while connecting", refused, connecting, true},
		{"timed out while connecting", late, connecting, true},
		{"closed while waiting", refused, waiting, true},
		{"timed out while waiting", late, waiting, false},
		{"canceled while connecting", canceled, connecting, false},
		{"failed after the answer", refused, answered, false},
	} {
		got := unanswered(c.err, c.stage)
		_, connection := errors.AsType[*connectionError](got)
		if connection != c.connection || !errors.Is(got, c.err) {
			t.Errorf("%s: unanswered gave %T %v", c.name, got, got)
		}
	}
}

// lapse is a network timeout
type lapse struct{}

func (lapse) Error() string   { return "i/o timeout" }
func (lapse) Timeout() bool   { return true }
func (lapse) Temporary() bool { return true }

// redirects lists HTTP redirect status codes followed by Go's HTTP client.
var redirects = []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
	http.StatusPermanentRedirect}

// camofoxAt returns a test config with a synthetic API key and Camofox URL backed by ${ICEBATH_TEST_CAMOFOX}.
func camofoxAt(t *testing.T, address string) *config.Config {
	t.Helper()
	t.Setenv(camofoxconfig.URLEnv, "")
	t.Setenv(camofoxconfig.APIKeyEnv, "key-secret")
	t.Setenv("ICEBATH_TEST_CAMOFOX", address)
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: browserconfig.Key, Title: "Browser"}})
	camofoxconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(camofoxconfig.URL, "${ICEBATH_TEST_CAMOFOX}"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// hostOf returns the host:port portion of address.
func hostOf(t *testing.T, address string) string {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Host
}

// visit records an HTTP request received by the test server.
type visit struct {
	method, host, path, auth, referer, query, body string
}

// bounce describes a redirect target and whether the API key should be forwarded.
type bounce struct {
	name, to string
	kept     bool
}

// origins serves loopback test handlers on two ports plus an IPv4-mapped IPv6 alias.
type origins struct {
	home, mapped, other string

	mu       sync.Mutex
	status   int
	location string
	visits   []visit
}

// listen starts the loopback test servers.
func listen(t *testing.T) *origins {
	t.Helper()
	o := &origins{}
	home := httptest.NewServer(o)
	t.Cleanup(home.Close)
	other := httptest.NewServer(o)
	t.Cleanup(other.Close)
	_, port, err := net.SplitHostPort(home.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	o.home, o.other = home.URL, other.URL
	o.mapped = "http://" + net.JoinHostPort("::ffff:127.0.0.1", port)
	return o
}

// cases returns same-origin, host-mismatch, and port-mismatch redirect targets.
func (o *origins) cases() []bounce {
	return []bounce{{"same origin", o.home, true}, {"host", o.mapped, false}, {"port", o.other, false}}
}

// route configures the /tabs status and Location header and clears recorded visits.
func (o *origins) route(status int, location string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.location, o.visits = status, location, nil
}

// taken returns a snapshot of recorded requests.
func (o *origins) taken() []visit {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.visits)
}

func (o *origins) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	o.mu.Lock()
	o.visits = append(o.visits, visit{method: r.Method, host: r.Host, path: r.URL.Path, auth: r.Header.Get("Authorization"),
		referer: r.Referer(), query: r.URL.RawQuery, body: string(body)})
	status, location := o.status, o.location
	o.mu.Unlock()
	switch r.URL.Path {
	case "/tabs":
		w.Header().Set("Location", location)
		w.WriteHeader(status)
	case "/loop":
		http.Redirect(w, r, "/loop", http.StatusFound)
	case "/moved":
		w.WriteHeader(http.StatusFound)
	default:
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"tabs":[]}`)
	}
}
