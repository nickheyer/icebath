package tools

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// basicCredentials is the Authorization header that the synthetic user info gives
var basicCredentials = "Basic " + base64.StdEncoding.EncodeToString([]byte("user-a:pass-a"))

// withUser returns the loopback address with the synthetic user info
func withUser(address string) string {
	return strings.Replace(address, "http://", "http://user-a:pass-a@", 1)
}

// probeHop is one request that a loopback test server got: the server, the path and the headers
type probeHop struct {
	server, path string
	header       http.Header
}

// probeHops records the requests that two loopback test servers get, in order
type probeHops struct {
	mu  sync.Mutex
	got []probeHop
}

func (p *probeHops) add(server string, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, probeHop{server: server, path: r.URL.Path, header: r.Header.Clone()})
}

func (p *probeHops) take() []probeHop {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.got
}

// serveProbes starts the servers home and other on two loopback ports. routes gets both addresses before either server starts and
// returns the redirects: the key is the server and the path, and the value is the Location. Every other request gets 200.
// serveProbes returns the request record and the home address.
func serveProbes(t *testing.T, routes func(home, other string) map[string]string) (*probeHops, string) {
	t.Helper()
	hops := &probeHops{}
	home, other := httptest.NewUnstartedServer(nil), httptest.NewUnstartedServer(nil)
	homeURL, otherURL := "http://"+home.Listener.Addr().String(), "http://"+other.Listener.Addr().String()
	to := routes(homeURL, otherURL)
	for name, server := range map[string]*httptest.Server{"home": home, "other": other} {
		server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hops.add(name, r)
			if next := to[name+r.URL.Path]; next != "" {
				http.Redirect(w, r, next, http.StatusFound)
				return
			}
			io.WriteString(w, "{}")
		})
		server.Start()
		t.Cleanup(server.Close)
	}
	return hops, homeURL
}

// httpReachable sends the user info to the browser address as Basic credentials and follows redirects with httpx.Redirect: a redirect
// on the origin keeps the credentials, and a redirect to another port has no Authorization header and no Referer, even when the
// Location repeats the user info or the chain comes back to the origin
func TestReachabilityKeepsTheCredentialsOnTheirOrigin(t *testing.T) {
	type want struct {
		server, path string
		credentials  bool
	}
	for _, c := range []struct {
		name   string
		routes func(home, other string) map[string]string
		hops   []want
	}{
		{"another port", func(home, other string) map[string]string {
			return map[string]string{"home/json/version": withUser(other) + "/json/version"}
		}, []want{{"home", "/json/version", true}, {"other", "/json/version", false}}},
		{"same origin", func(home, other string) map[string]string {
			return map[string]string{"home/json/version": "/devtools"}
		}, []want{{"home", "/json/version", true}, {"home", "/devtools", true}}},
		{"back to the origin", func(home, other string) map[string]string {
			return map[string]string{"home/json/version": other + "/bounce", "other/bounce": withUser(home) + "/back"}
		}, []want{{"home", "/json/version", true}, {"other", "/bounce", false}, {"home", "/back", false}}},
	} {
		hops, home := serveProbes(t, c.routes)
		address, err := url.Parse(withUser(home))
		if err != nil {
			t.Fatal(err)
		}
		if !httpReachable(context.Background(), none, address, 5*time.Second) {
			t.Errorf("%s: the browser is not reachable", c.name)
		}
		got := hops.take()
		if len(got) != len(c.hops) {
			t.Fatalf("%s: the servers got %+v", c.name, got)
		}
		for i, hop := range got {
			expected := c.hops[i]
			if hop.server != expected.server || hop.path != expected.path {
				t.Errorf("%s: request %d went to %s %s, want %s %s", c.name, i, hop.server, hop.path, expected.server, expected.path)
			}
			switch authorization := hop.header.Get("Authorization"); {
			case expected.credentials && authorization != basicCredentials:
				t.Errorf("%s: request %d sent Authorization %q, want the Basic credentials", c.name, i, authorization)
			case !expected.credentials && (authorization != "" || hop.header.Get("Referer") != ""):
				t.Errorf("%s: request %d sent Authorization %q and Referer %q", c.name, i, authorization, hop.header.Get("Referer"))
			}
		}
	}
}

// A refused address and an unreachable browser give the address with the key, the path token and the password masked, and still give
// the host
func TestConnectFailuresShowNoKey(t *testing.T) {
	const token = "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8s9T0u1V2w3X4y5Z6"
	cfg := browserConfig(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	b := &Browser{}
	for _, c := range []struct {
		address, host string
		refused       bool
	}{
		{"ftp://user-a:pass-secret-a@cloud.example/" + token + "?apiKey=key-secret-a", "cloud.example", true},
		{"wss://cloud.example:99999/session?apiKey=key-secret-a", "cloud.example:99999", true},
		{"wss://user-a:pass-secret-a@cloud.example:0/devtools/browser/x?token=key-secret-a", "cloud.example:0", true},
		{"http://[::1/json?apiKey=key-secret-a", "[::1", true},
		{"ws://" + gone + "/devtools/browser/" + token + "?token=key-secret-a", gone, false},
	} {
		_, _, err := b.Connect(context.Background(), cfg, c.address, nil)
		if err == nil {
			t.Fatalf("%s: the address was accepted", c.host)
		}
		if _, refused := errors.AsType[*BadAddress](err); refused != c.refused {
			t.Errorf("%s: the failure %v is a refusal: %v, want %v", c.host, err, refused, c.refused)
		}
		said := err.Error()
		for _, secret := range []string{"key-secret-a", "pass-secret-a", token} {
			if strings.Contains(said, secret) {
				t.Errorf("%s: the failure shows %s: %s", c.host, secret, said)
			}
		}
		if !strings.Contains(said, c.host) {
			t.Errorf("the failure does not give %s: %s", c.host, said)
		}
	}
}

// Masked gives every endpoint text the masking that redactEndpoint applies for the profile
func TestMaskedIsTheEndpointRedaction(t *testing.T) {
	cfg := browserConfig(t)
	for _, text := range []string{
		"wss://cloud.example/devtools/browser/x?token=key-secret-a",
		"wss://user-a:pass-secret-a@cloud.example/session",
		"http://127.0.0.1:9222",
	} {
		if got := Masked(cfg, text); got != redactEndpoint(cfg, text) || strings.Contains(got, "secret") {
			t.Errorf("Masked(%q) = %q", text, got)
		}
	}
}
