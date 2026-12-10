package mcp

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// home is the synthetic origin used for credentials in these tests.
const home = "https://mcp.example.test"

// secrets lists credential headers attached to origin requests.
var secrets = map[string]string{"Authorization": "Bearer token-a", "Cookie": "sid=cookie-a", "Mcp-Session-Id": "session-a", "X-Api-Key": "key-a"}

// origins is a test RoundTripper and loopback server that records request headers and target URLs per path and handles ?to= redirects.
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
			http.Redirect(w, r, to, http.StatusTemporaryRedirect)
		}
	}))
	t.Cleanup(o.server.Close)
	return o
}

// RoundTrip records the target URL and forwards the request over HTTP to the loopback test server.
func (o *origins) RoundTrip(req *http.Request) (*http.Response, error) {
	address := *req.URL
	o.mu.Lock()
	o.went[req.URL.Path] = &address
	o.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = "http", o.server.Listener.Addr().String()
	return o.server.Client().Transport.RoundTrip(out)
}

// seen returns the recorded headers for path, or nil if no request reached it.
func (o *origins) seen(path string) http.Header {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.heard[path]
}

// address returns the recorded URL for path, or nil if no request reached it.
func (o *origins) address(path string) *url.URL {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.went[path]
}

// hop builds a redirect URL on origin with a query credential that propagates into Referer.
func hop(origin, target string) string {
	return origin + "/hop?key=query-a&to=" + url.QueryEscape(target)
}

// sent issues a GET request to address carrying secrets and a non-secret X-Tenant header.
func sent(t *testing.T, o *origins, opts HTTPOptions, address string) {
	t.Helper()
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	c.Transport = o
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range secrets {
		req.Header.Set(name, value)
	}
	req.Header.Set("X-Tenant", "tenant-a")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}

func TestRedirectKeepsCredentialsOnOrigin(t *testing.T) {
	o := newOrigins(t)
	sent(t, o, HTTPOptions{URL: home}, home+"/first")
	sent(t, o, HTTPOptions{URL: home}, hop(home, "https://MCP.example.test:443/same"))
	for _, path := range []string{"/first", "/same"} {
		got := o.seen(path)
		if got == nil {
			t.Fatalf("no request reached %s", path)
		}
		for name, value := range secrets {
			if got.Get(name) != value {
				t.Errorf("%s at %s = %q, want %q", name, path, got.Get(name), value)
			}
		}
	}
	if got := o.seen("/same").Get("Referer"); !strings.Contains(got, "key=query-a") {
		t.Errorf("same-origin Referer = %q, want original URL with query", got)
	}
}

func TestRedirectDropsCredentialsOffOrigin(t *testing.T) {
	targets := map[string]string{"scheme": "http://mcp.example.test/scheme", "host": "https://other.example.test/host",
		"port": "https://mcp.example.test:8443/port"}
	for change, target := range targets {
		t.Run(change, func(t *testing.T) {
			o := newOrigins(t)
			sent(t, o, HTTPOptions{URL: home}, hop(home, target))
			got := o.seen("/" + change)
			if got == nil {
				t.Fatalf("redirect did not reach %s", target)
			}
			for _, name := range []string{"Authorization", "Cookie", "Mcp-Session-Id", "X-Api-Key", "Referer"} {
				if value := got.Get(name); value != "" {
					t.Errorf("%s = %q leaked to %s after %s change", name, value, target, change)
				}
			}
			if got.Get("X-Tenant") != "tenant-a" {
				t.Errorf("X-Tenant = %q at %s, want preserved when Strict is false", got.Get("X-Tenant"), target)
			}
		})
	}
}

func TestRedirectStrictDropsConfiguredHeaders(t *testing.T) {
	o := newOrigins(t)
	opts := HTTPOptions{URL: home, Configured: map[string]bool{"x-tenant": true}, Strict: true}
	sent(t, o, opts, hop(home, home+"/same"))
	sent(t, o, opts, hop(home, "https://mcp.example.test:8443/port"))
	if got := o.seen("/same").Get("X-Tenant"); got != "tenant-a" {
		t.Errorf("same-origin X-Tenant = %q, want tenant-a", got)
	}
	if got := o.seen("/port").Get("X-Tenant"); got != "" {
		t.Errorf("cross-port X-Tenant = %q, want stripped when Strict is true", got)
	}
}

func TestRedirectStopsMessageOffOrigin(t *testing.T) {
	o := newOrigins(t)
	c, err := NewClient(HTTPOptions{URL: home})
	if err != nil {
		t.Fatal(err)
	}
	c.Transport = o
	statuses := map[string]int{}
	for _, target := range []string{home + "/kept", "https://mcp.example.test:8443/posted"} {
		req, err := http.NewRequest(http.MethodPost, hop(home, target), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		statuses[target] = resp.StatusCode
	}
	if o.seen("/kept") == nil || statuses[home+"/kept"] != http.StatusOK {
		t.Errorf("same-origin POST redirect was not followed: status %d", statuses[home+"/kept"])
	}
	if o.seen("/posted") != nil || statuses["https://mcp.example.test:8443/posted"] != http.StatusTemporaryRedirect {
		t.Errorf("cross-origin POST redirect was unexpectedly followed: status %d", statuses["https://mcp.example.test:8443/posted"])
	}
}

func TestRedirectNeverBringsCredentialsBack(t *testing.T) {
	o := newOrigins(t)
	sent(t, o, HTTPOptions{URL: home}, hop(home, hop("https://other.example.test", home+"/back")))
	got := o.seen("/back")
	if got == nil {
		t.Fatal("redirect chain did not return to origin")
	}
	for name := range secrets {
		if value := got.Get(name); value != "" {
			t.Errorf("%s = %q leaked back to origin after cross-origin hop", name, value)
		}
	}
}

// TestRedirectKeepsAddressCredentialsOnOrigin verifies that userinfo and credential query parameters pass to same-origin redirects and are stripped on cross-origin redirects while non-secret query parameters remain.
func TestRedirectKeepsAddressCredentialsOnOrigin(t *testing.T) {
	const keyed = "https://user-a:pass-a@mcp.example.test"
	for path, target := range map[string]string{
		"/kept": keyed + "/kept?key=query-a&q=words",
		"/left": "https://user-a:pass-a@other.example.test/left?key=query-a&q=words",
	} {
		o := newOrigins(t)
		sent(t, o, HTTPOptions{URL: keyed}, hop(keyed, target))
		got := o.address(path)
		if got == nil {
			t.Fatalf("redirect did not reach %s", target)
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

// TestRedirectDropsHeaderKeysNotInCanonicalForm verifies redirect header filtering for lowercase header keys: credential headers are always dropped cross-origin, configured headers are dropped when Strict is true, and plain headers are preserved.
func TestRedirectDropsHeaderKeysNotInCanonicalForm(t *testing.T) {
	for strict, tenant := range map[bool]string{false: "tenant-a", true: ""} {
		o := newOrigins(t)
		c, err := NewClient(HTTPOptions{URL: home, Configured: map[string]bool{"x-tenant": true}, Strict: strict})
		if err != nil {
			t.Fatal(err)
		}
		c.Transport = o
		req, err := http.NewRequest(http.MethodGet, hop(home, "https://other.example.test/raw"), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header["x-api-key"] = []string{"key-a"}
		req.Header["x-tenant"] = []string{"tenant-a"}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if first := o.seen("/hop"); first.Get("X-Api-Key") != "key-a" || first.Get("X-Tenant") != "tenant-a" {
			t.Errorf("strict=%v: origin received %v", strict, first)
		}
		got := o.seen("/raw")
		if got == nil {
			t.Fatal("redirect did not reach target origin")
		}
		if got.Get("X-Api-Key") != "" || got.Get("X-Tenant") != tenant {
			t.Errorf("strict=%v: target origin received X-Api-Key=%q, X-Tenant=%q", strict, got.Get("X-Api-Key"), got.Get("X-Tenant"))
		}
	}
}

// TestRedirectStopsAtTheTenthRedirect verifies that 9 same-origin redirects succeed and the 10th fails.
func TestRedirectStopsAtTheTenthRedirect(t *testing.T) {
	for count, reached := range map[int]bool{9: true, 10: false} {
		o := newOrigins(t)
		c, err := NewClient(HTTPOptions{URL: home})
		if err != nil {
			t.Fatal(err)
		}
		c.Transport = o
		address := home + "/end"
		for range count {
			address = hop(home, address)
		}
		resp, err := c.Get(address)
		if resp != nil {
			resp.Body.Close()
		}
		if (err == nil) != reached || (o.seen("/end") != nil) != reached {
			t.Errorf("%d redirects: err=%v", count, err)
		}
	}
}
