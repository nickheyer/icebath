package credentials

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// TestTokenRequestsKeepTheBodyOnTheirOrigin checks every token request shape (a refresh token grant with client_secret_basic, an
// authorization code grant with a PKCE verifier, a device code grant, and a JSON code exchange) on Client, on Compact and on a plain
// client without a redirect check. A 307 or 308 on the endpoint origin posts the body and the credentials again. A 307 or 308 to
// another port or host comes back as the reply before the other server gets anything, so the body never leaves the origin. A 302 or 303
// to another origin reaches it as a GET without the body, the Authorization header and the Referer
func TestTokenRequestsKeepTheBodyOnTheirOrigin(t *testing.T) {
	o := serveOAuth(t)
	none := httpx.Env(func(string) string { return "" })
	clients := map[string]func() *http.Client{
		"Client":  func() *http.Client { return Client(none, 10*time.Second) },
		"Compact": func() *http.Client { return Compact(none, 10*time.Second) },
		"plain":   func() *http.Client { return &http.Client{Timeout: 10 * time.Second} },
	}
	basic := map[string]string{"Authorization": "Basic Y2xpZW50LWE6Y2xpZW50LXNlY3JldA=="}
	grants := map[string]func(client *http.Client, address string) (*Reply, error){
		"refresh token": func(client *http.Client, address string) (*Reply, error) {
			return PostForm(context.Background(), client, address, url.Values{"grant_type": {"refresh_token"},
				"refresh_token": {"refresh-secret"}, "client_id": {"client-a"}, "client_secret": {"client-secret"}}, basic)
		},
		"authorization code": func(client *http.Client, address string) (*Reply, error) {
			return PostForm(context.Background(), client, address, url.Values{"grant_type": {"authorization_code"}, "code": {"code-secret"},
				"code_verifier": {"verifier-secret"}, "redirect_uri": {"http://127.0.0.1/callback"}, "client_id": {"client-a"}}, nil)
		},
		"device code": func(client *http.Client, address string) (*Reply, error) {
			return PostForm(context.Background(), client, address, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
				"device_code": {"device-secret"}, "client_id": {"client-a"}}, nil)
		},
		"JSON code": func(client *http.Client, address string) (*Reply, error) {
			return PostJSON(context.Background(), client, address, map[string]string{"code": "code-secret", "code_verifier": "verifier-secret"},
				basic)
		},
	}
	for clientName, client := range clients {
		for grantName, grant := range grants {
			for _, c := range o.cases() {
				for _, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
					name := clientName + " " + grantName + " " + c.name
					o.route(status, c.to)
					reply, err := grant(client(), o.home+"/token")
					hops := o.taken()
					if err != nil {
						t.Fatalf("%s %d: %v", name, status, err)
					}
					if len(hops) == 0 || hops[0].method != http.MethodPost || !strings.Contains(hops[0].body, "secret") {
						t.Fatalf("%s %d: the token request came in the form %+v", name, status, hops)
					}
					resent := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
					switch {
					case c.kept && resent:
						if reply.Status != http.StatusOK || len(hops) != 2 || hops[1].method != http.MethodPost || hops[1].body != hops[0].body ||
							hops[1].header.Get("Authorization") != hops[0].header.Get("Authorization") {
							t.Errorf("%s %d: the redirect on the origin came to %+v", name, status, hops)
						}
					case resent:
						if reply.Status != status || len(hops) != 1 {
							t.Errorf("%s %d: the body bound for another origin came to %+v with the reply %d", name, status, hops, reply.Status)
						}
					case reply.Status != http.StatusOK || len(hops) != 2 || hops[1].method != http.MethodGet || hops[1].body != "":
						t.Errorf("%s %d: the redirect came to %+v with the reply %d", name, status, hops, reply.Status)
					case !c.kept && (hops[1].header.Get("Authorization") != "" || hops[1].referer != ""):
						t.Errorf("%s %d: the other origin got a credential: %+v", name, status, hops[1])
					}
				}
			}
		}
	}
	// A sign-in read with a token in its header keeps the token on the endpoint origin
	for _, c := range o.cases() {
		o.route(http.StatusFound, c.to)
		reply, err := Get(context.Background(), Client(none, 10*time.Second), o.home+"/token", map[string]string{"Authorization": "token gh-secret"})
		hops := o.taken()
		if err != nil || reply.Status != http.StatusOK || len(hops) != 2 || hops[0].header.Get("Authorization") != "token gh-secret" {
			t.Fatalf("%s: the read came to %+v: %v", c.name, hops, err)
		}
		if (hops[1].header.Get("Authorization") == "token gh-secret") != c.kept || !c.kept && hops[1].referer != "" {
			t.Errorf("%s: the redirect came in the form %+v", c.name, hops[1])
		}
	}
}

// oauthHop is one request that a test server took
type oauthHop struct {
	method, referer, body string
	header                http.Header
}

// oauthOrigins serves one handler at three loopback addresses: home, mapped (the home port under its IPv4-mapped IPv6 host, another host
// on the same port) and other (a second port). /token answers the routed redirect, and every other path answers {} as JSON
type oauthOrigins struct {
	home, mapped, other string

	mu     sync.Mutex
	status int
	to     string
	hops   []oauthHop
}

// serveOAuth starts the two test servers on loopback
func serveOAuth(t *testing.T) *oauthOrigins {
	t.Helper()
	o := &oauthOrigins{}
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

// cases returns a redirect on the same origin, one to another host on the same port and one to another port, and reports for each
// redirect whether the credentials may follow it
func (o *oauthOrigins) cases() []struct {
	name, to string
	kept     bool
} {
	return []struct {
		name, to string
		kept     bool
	}{{"same origin", o.home + "/next", true}, {"host", o.mapped + "/next", false}, {"port", o.other + "/next", false}}
}

// route sets the redirect status and address, and forgets the requests taken so far
func (o *oauthOrigins) route(status int, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.to, o.hops = status, to, nil
}

// taken returns the requests that the servers took since the last route
func (o *oauthOrigins) taken() []oauthHop {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.hops)
}

func (o *oauthOrigins) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	o.mu.Lock()
	o.hops = append(o.hops, oauthHop{method: r.Method, referer: r.Referer(), body: string(body), header: r.Header.Clone()})
	status, to := o.status, o.to
	o.mu.Unlock()
	if r.URL.Path == "/token" {
		w.Header().Set("Location", to)
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}
