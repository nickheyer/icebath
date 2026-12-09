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

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	camofoxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
)

// TestRequestsKeepTheKeyOnTheCamofoxOrigin checks that a call sends the API key to the Camofox address and to a redirect on the same
// origin, and that a redirect to another host or port gets neither the key nor a Referer, for every redirect status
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
				t.Fatalf("%s, %d: the servers took %+v", c.name, status, visits)
			}
			first, next := visits[0], visits[1]
			if first.path != "/tabs" || first.auth != "Bearer key-secret" || first.query != "userId=user-a" {
				t.Fatalf("%s, %d: the first request came in the form %+v", c.name, status, first)
			}
			if next.path != "/next" || next.host != hostOf(t, c.to) || next.method != http.MethodGet {
				t.Fatalf("%s, %d: the redirect came in the form %+v", c.name, status, next)
			}
			if c.kept && next.auth != "Bearer key-secret" {
				t.Errorf("%s, %d: a redirect on the Camofox origin lost the key: %+v", c.name, status, next)
			}
			if !c.kept && (next.auth != "" || next.referer != "") {
				t.Errorf("%s, %d: a redirect to another origin got a credential: %+v", c.name, status, next)
			}
		}
	}
}

// TestTheBodyStaysOnTheCamofoxOrigin checks a POST with a JSON body. A 307 or 308 on the Camofox origin sends the body and the key again.
// A 307 or 308 off the origin stops with an httpError that shows the target without its query and the Camofox address as written, and
// the other origin never gets a request. A 301, 302 or 303 turns into a GET without the body, which another origin gets without the key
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
				t.Fatalf("%s, %d: the first request came in the form %+v", c.name, status, visits)
			}
			if !c.kept && resent {
				failure, ok := errors.AsType[*httpError](err)
				if !ok || failure.status != status || len(visits) != 1 {
					t.Errorf("%s, %d: the body bound for another origin ended with %v after %+v", c.name, status, err, visits)
					continue
				}
				if !strings.Contains(failure.text, "pointed to "+c.to+"/next,") || strings.Contains(failure.text, "redirect-secret") ||
					!strings.Contains(failure.text, "${ICEBATH_TEST_CAMOFOX}/tabs") || strings.Contains(failure.text, o.home+"/") {
					t.Errorf("%s, %d: the refused redirect says %q", c.name, status, failure.text)
				}
				continue
			}
			if err != nil || len(visits) != 2 {
				t.Errorf("%s, %d: the call ended with %v after %+v", c.name, status, err, visits)
				continue
			}
			next := visits[1]
			switch {
			case resent && (next.method != http.MethodPost || next.body != sent || next.auth != "Bearer key-secret"):
				t.Errorf("%s, %d: the Camofox origin got the body again in the form %+v", c.name, status, next)
			case !resent && (next.method != http.MethodGet || next.body != ""):
				t.Errorf("%s, %d: the redirect after a POST came in the form %+v", c.name, status, next)
			case !resent && !c.kept && (next.auth != "" || next.referer != ""):
				t.Errorf("%s, %d: a redirect to another origin got a credential: %+v", c.name, status, next)
			}
		}
	}
}

// TestDirectCallsRefuseRedirects checks that a direct call, which a page script with a secret takes, answers every redirect with an
// httpError and sends nothing to the target, even on the Camofox origin. A redirect without a Location is an httpError on any call
func TestDirectCallsRefuseRedirects(t *testing.T) {
	o := listen(t)
	s := &scope{ctx: context.Background(), cfg: camofoxAt(t, o.home)}
	for _, c := range o.cases() {
		for _, status := range redirects {
			o.route(status, c.to+"/next")
			_, err := s.request(http.MethodPost, "/tabs", 5, nil, map[string]any{"expression": "secret-script"}, true)
			failure, ok := errors.AsType[*httpError](err)
			if visits := o.taken(); !ok || failure.status != status || len(visits) != 1 || visits[0].auth != "Bearer key-secret" {
				t.Errorf("%s, %d: a direct call ended with %v after %+v", c.name, status, err, visits)
			}
		}
	}
	o.route(http.StatusFound, "")
	_, err := s.get("/moved", nil, 5)
	failure, ok := errors.AsType[*httpError](err)
	if !ok || failure.status != http.StatusFound || !strings.Contains(failure.text, "with no redirect address") {
		t.Errorf("a redirect without a Location ended with %v", err)
	}
}

// TestARedirectLoopIsNotAConnectionFailure checks that a redirect loop on the Camofox origin ends after 10 requests with an error that is
// not a connectionError, while a call to a closed port gives a connectionError
func TestARedirectLoopIsNotAConnectionFailure(t *testing.T) {
	o := listen(t)
	s := &scope{ctx: context.Background(), cfg: camofoxAt(t, o.home)}
	o.route(0, "")
	_, err := s.get("/loop", nil, 5)
	if visits := o.taken(); err == nil || len(visits) != 10 {
		t.Fatalf("a redirect loop ended with %v after %d requests", err, len(visits))
	}
	if _, ok := errors.AsType[*connectionError](err); ok {
		t.Fatalf("a redirect loop counts as a connection failure: %v", err)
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
		t.Fatalf("a call to a closed port ended with %v", err)
	}
}

// TestOnlyAnUnansweredRequestIsAConnectionFailure checks unanswered for each stage: a failure before an answer is a connectionError
// unless the context canceled the call or the answer timed out after the request went out, and a failure after an answer stays unchanged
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

// redirects lists every status that Go follows as a redirect
var redirects = []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
	http.StatusPermanentRedirect}

// camofoxAt returns the default profile with a synthetic API key and the Camofox address written as ${ICEBATH_TEST_CAMOFOX}, a variable
// set to the address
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

// hostOf returns the host and the port in the address
func hostOf(t *testing.T, address string) string {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Host
}

// visit is one request that a test server took
type visit struct {
	method, host, path, auth, referer, query, body string
}

// bounce is one redirect target, and whether the API key may follow it
type bounce struct {
	name, to string
	kept     bool
}

// origins serves one handler on loopback at three addresses: home, mapped, which is the home port under its IPv4-mapped IPv6 host, and
// other, a second port. /tabs answers with the status and the Location from route, /loop redirects to itself, /moved answers 302
// without a Location, and every other path answers a JSON object
type origins struct {
	home, mapped, other string

	mu       sync.Mutex
	status   int
	location string
	visits   []visit
}

// listen starts the test servers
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

// cases returns a redirect target on the Camofox origin and one target for each change of host and port
func (o *origins) cases() []bounce {
	return []bounce{{"same origin", o.home, true}, {"host", o.mapped, false}, {"port", o.other, false}}
}

// route sets the status and the Location that /tabs answers with, and forgets the requests taken so far
func (o *origins) route(status int, location string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.location, o.visits = status, location, nil
}

// taken returns the requests that the servers took since the last route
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
