package packages

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// home is the synthetic origin owning the hub token and source header in these tests.
const home = "https://assets.example.test"

// origins is a local test RoundTripper and server recording request headers and full URLs per path.
type origins struct {
	server *httptest.Server
	mu     sync.Mutex
	heard  map[string]http.Header
	went   map[string]*url.URL
}

func newOrigins(t *testing.T) *origins {
	o := &origins{heard: map[string]http.Header{}, went: map[string]*url.URL{}}
	o.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.heard[r.URL.Path] = r.Header.Clone()
		o.mu.Unlock()
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
		}
	}))
	t.Cleanup(o.server.Close)
	return o
}

// RoundTrip records the full request URL and forwards requests over HTTP to the local test server.
func (o *origins) RoundTrip(req *http.Request) (*http.Response, error) {
	address := *req.URL
	o.mu.Lock()
	o.went[req.URL.Path] = &address
	o.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = "http", o.server.Listener.Addr().String()
	return o.server.Client().Transport.RoundTrip(out)
}

// seen returns recorded request headers for path, or nil if unvisited.
func (o *origins) seen(path string) http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heard[path]
}

// address returns the recorded full URL for path, or nil if unvisited.
func (o *origins) address(path string) *url.URL {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.went[path]
}

// hop builds an origin URL redirecting to target with a credential query parameter.
func hop(origin, target string) string {
	return origin + "/hop?key=query-a&to=" + url.QueryEscape(target)
}

// fetched sends a ranged GET request with auth and source headers through the fetch client.
func fetched(t *testing.T, o *origins, address string) error {
	t.Helper()
	c := client(nil)
	c.Transport = o
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Authorization", "Bearer hub-token-a")
	req.Header.Set("X-Hub-Project", "project-a")
	req.Header.Set("Range", "bytes=0-9")
	req.Header.Set("If-Range", `"etag-a"`)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// portableKept verifies that non-credential request headers reached path.
func portableKept(t *testing.T, got http.Header, path string) {
	t.Helper()
	want := map[string]string{"User-Agent": userAgent, "Accept-Encoding": "identity", "Range": "bytes=0-9", "If-Range": `"etag-a"`}
	for name, value := range want {
		if got.Get(name) != value {
			t.Errorf("%s at %s = %q, want %q", name, path, got.Get(name), value)
		}
	}
}

func TestFetchRedirectKeepsHeadersOnOrigin(t *testing.T) {
	o := newOrigins(t)
	if err := fetched(t, o, home+"/first"); err != nil {
		t.Fatal(err)
	}
	if err := fetched(t, o, hop(home, "https://ASSETS.example.test:443/same")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/first", "/same"} {
		got := o.seen(path)
		if got == nil {
			t.Fatalf("no request reached %s", path)
		}
		if got.Get("Authorization") != "Bearer hub-token-a" || got.Get("X-Hub-Project") != "project-a" {
			t.Errorf("headers at %s = %v, want hub token and source header", path, got)
		}
		portableKept(t, got, path)
	}
	if got := o.seen("/same").Get("Referer"); !strings.Contains(got, "key=query-a") {
		t.Errorf("Referer on origin = %q, want previous URL with query", got)
	}
}

func TestFetchRedirectDropsHeadersOffOrigin(t *testing.T) {
	hops := []struct{ change, from, target string }{
		{"host", home, "https://cdn.example.test/host"},
		{"subdomain", home, "https://cdn.assets.example.test/subdomain"},
		{"port", home, "https://assets.example.test:8443/port"},
		{"scheme", "http://localhost:7000", "https://localhost:7000/scheme"},
		{"loopback-port", "http://127.0.0.1:7000", "http://127.0.0.1:7001/loopback-port"},
	}
	for _, h := range hops {
		t.Run(h.change, func(t *testing.T) {
			o := newOrigins(t)
			if err := fetched(t, o, hop(h.from, h.target)); err != nil {
				t.Fatal(err)
			}
			got := o.seen("/" + h.change)
			if got == nil {
				t.Fatalf("redirect never reached %s", h.target)
			}
			for _, name := range []string{"Authorization", "X-Hub-Project", "Referer"} {
				if value := got.Get(name); value != "" {
					t.Errorf("%s = %q reached %s after %s changed", name, value, h.target, h.change)
				}
			}
			portableKept(t, got, h.target)
		})
	}
}

func TestFetchRedirectRefusesPlainHTTP(t *testing.T) {
	o := newOrigins(t)
	err := fetched(t, o, hop(home, "http://assets.example.test/plain"))
	if _, ok := errors.AsType[*DownloadError](err); !ok {
		t.Fatalf("error = %v, want DownloadError for redirect to plain HTTP", err)
	}
	if got := o.seen("/plain"); got != nil {
		t.Errorf("redirect to plain HTTP was followed with %v", got)
	}
}

func TestFetchRedirectNeverBringsHeadersBack(t *testing.T) {
	o := newOrigins(t)
	if err := fetched(t, o, hop(home, hop("https://cdn.example.test", home+"/back"))); err != nil {
		t.Fatal(err)
	}
	got := o.seen("/back")
	if got == nil {
		t.Fatal("redirects never returned to origin")
	}
	if got.Get("Authorization") != "" || got.Get("X-Hub-Project") != "" {
		t.Errorf("headers back on origin = %v, want hub token and source header stripped after cross-origin hop", got)
	}
	portableKept(t, got, "/back")
}

// TestFetchRedirectKeepsAddressCredentialsOnOrigin verifies that URL userinfo and credential query params stay on same-origin redirects and are stripped cross-origin.
func TestFetchRedirectKeepsAddressCredentialsOnOrigin(t *testing.T) {
	const keyed = "https://user-a:pass-a@assets.example.test"
	for path, target := range map[string]string{
		"/kept": keyed + "/kept?key=query-a&q=words",
		"/left": "https://user-a:pass-a@cdn.example.test/left?key=query-a&q=words",
	} {
		o := newOrigins(t)
		if err := fetched(t, o, hop(keyed, target)); err != nil {
			t.Fatal(err)
		}
		got := o.address(path)
		if got == nil {
			t.Fatalf("redirect never reached %s", target)
		}
		kept := path == "/kept"
		if (got.User.String() == "user-a:pass-a") != kept || got.Query().Has("key") != kept || got.Query().Get("q") != "words" {
			t.Errorf("redirect to %s resolved to %s", target, got)
		}
		if first := o.address("/hop"); first == nil || first.User.String() != "user-a:pass-a" || first.Query().Get("key") != "query-a" {
			t.Errorf("initial request URL = %v", first)
		}
	}
}

// TestFetchRedirectRefusalHidesTheAddressCredentials verifies that a refused plain-HTTP redirect error omits URL userinfo and query.
func TestFetchRedirectRefusalHidesTheAddressCredentials(t *testing.T) {
	o := newOrigins(t)
	err := fetched(t, o, hop(home, "http://user-a:pass-a@assets.example.test/plain?key=query-a"))
	refused, ok := errors.AsType[*DownloadError](err)
	if !ok || refused.Message != "Server redirected to non-HTTPS URL: http://assets.example.test/plain" {
		t.Fatalf("error = %v, want DownloadError showing bare target URL", err)
	}
}

// TestFetchRedirectStopsAtTheTenthRedirect verifies that 9 same-origin redirects succeed and the 10th fails with a non-DownloadError.
func TestFetchRedirectStopsAtTheTenthRedirect(t *testing.T) {
	for count, reached := range map[int]bool{9: true, 10: false} {
		o := newOrigins(t)
		address := home + "/end"
		for range count {
			address = hop(home, address)
		}
		err := fetched(t, o, address)
		if _, refused := errors.AsType[*DownloadError](err); (err == nil) != reached || refused || (o.seen("/end") != nil) != reached {
			t.Errorf("%d redirects: chain ended with %v", count, err)
		}
	}
}
