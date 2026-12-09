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

// home is the synthetic origin that owns the hub token and the source header in these tests
const home = "https://assets.example.test"

// origins is a loopback server that every synthetic origin reaches. It records the request headers by path, and sends a request with a
// to parameter on to that address. Its transport records the full address for each request by path, with the user info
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

// RoundTrip records the full request address, then sends the request over plain http to the loopback server, whatever scheme, host and
// port its address names
func (o *origins) RoundTrip(req *http.Request) (*http.Response, error) {
	address := *req.URL
	o.mu.Lock()
	o.went[req.URL.Path] = &address
	o.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = "http", o.server.Listener.Addr().String()
	return o.server.Client().Transport.RoundTrip(out)
}

// seen returns the headers the request for the path brought, nil when none came
func (o *origins) seen(path string) http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heard[path]
}

// address returns the full address that the transport took for the path, nil when none came
func (o *origins) address(path string) *url.URL {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.went[path]
}

// hop returns an address on the origin that redirects to the target. Its query holds a token, which the next request carries in its
// Referer
func hop(origin, target string) string {
	return origin + "/hop?key=query-a&to=" + url.QueryEscape(target)
}

// fetched sends a ranged download request with a hub token and a source header through the fetch client on the test transport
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

// portableKept fails the test when a header that asks for the bytes did not reach the path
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
			t.Errorf("headers at %s = %v, want the hub token and the source header", path, got)
		}
		portableKept(t, got, path)
	}
	if got := o.seen("/same").Get("Referer"); !strings.Contains(got, "key=query-a") {
		t.Errorf("Referer on the origin = %q, want the address before with its query", got)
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
				t.Fatalf("the redirect never reached %s", h.target)
			}
			for _, name := range []string{"Authorization", "X-Hub-Project", "Referer"} {
				if value := got.Get(name); value != "" {
					t.Errorf("%s = %q reached %s after the %s changed", name, value, h.target, h.change)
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
		t.Fatalf("error = %v, want a DownloadError for the redirect to plain http", err)
	}
	if got := o.seen("/plain"); got != nil {
		t.Errorf("the redirect to plain http was followed with %v", got)
	}
}

func TestFetchRedirectNeverBringsHeadersBack(t *testing.T) {
	o := newOrigins(t)
	if err := fetched(t, o, hop(home, hop("https://cdn.example.test", home+"/back"))); err != nil {
		t.Fatal(err)
	}
	got := o.seen("/back")
	if got == nil {
		t.Fatal("the redirects never came back to the origin")
	}
	if got.Get("Authorization") != "" || got.Get("X-Hub-Project") != "" {
		t.Errorf("headers back on the origin = %v, want the hub token and the source header dropped after a hop to another host", got)
	}
	portableKept(t, got, "/back")
}

// TestFetchRedirectKeepsAddressCredentialsOnOrigin checks that the user info and a credential query parameter in a source address go to
// a redirect on the origin, and that a redirect to another origin that repeats them gets neither but keeps the plain query parameter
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
			t.Fatalf("the redirect never reached %s", target)
		}
		kept := path == "/kept"
		if (got.User.String() == "user-a:pass-a") != kept || got.Query().Has("key") != kept || got.Query().Get("q") != "words" {
			t.Errorf("the redirect to %s went to %s", target, got)
		}
		if first := o.address("/hop"); first == nil || first.User.String() != "user-a:pass-a" || first.Query().Get("key") != "query-a" {
			t.Errorf("the source address went as %v", first)
		}
	}
}

// TestFetchRedirectRefusalHidesTheAddressCredentials checks that a refused redirect to plain http shows the target without its user info
// and query
func TestFetchRedirectRefusalHidesTheAddressCredentials(t *testing.T) {
	o := newOrigins(t)
	err := fetched(t, o, hop(home, "http://user-a:pass-a@assets.example.test/plain?key=query-a"))
	refused, ok := errors.AsType[*DownloadError](err)
	if !ok || refused.Message != "The server tried to send icebath to http://assets.example.test/plain, which is not an https address." {
		t.Fatalf("error = %v, want a DownloadError that shows the bare target", err)
	}
}

// TestFetchRedirectStopsAtTheTenthRedirect checks that a chain of 9 redirects on the origin reaches its end and that the tenth redirect
// fails with an error that is not a DownloadError
func TestFetchRedirectStopsAtTheTenthRedirect(t *testing.T) {
	for count, reached := range map[int]bool{9: true, 10: false} {
		o := newOrigins(t)
		address := home + "/end"
		for range count {
			address = hop(home, address)
		}
		err := fetched(t, o, address)
		if _, refused := errors.AsType[*DownloadError](err); (err == nil) != reached || refused || (o.seen("/end") != nil) != reached {
			t.Errorf("%d redirects: the chain ended with %v", count, err)
		}
	}
}
