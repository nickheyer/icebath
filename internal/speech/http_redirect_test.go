package speech

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSendKeepsTheKeyOnItsOrigin checks that Send sends the service key headers and the body to the first address and to a 307 or 308
// on the same origin, that a 307 or 308 to another port or host comes back as the answer before the other server gets anything and that
// Failed reports it with the redirect address, and that a 302 or 303 to another origin reaches it as a GET without the body, the key
// headers and the Referer
func TestSendKeepsTheKeyOnItsOrigin(t *testing.T) {
	o := serveSpeech(t)
	keys := map[string]string{"xi-api-key": "key-a", "Authorization": "Bearer key-b"}
	keyed := func(h speechHop) bool {
		return h.header.Get("xi-api-key") == "key-a" && h.header.Get("Authorization") == "Bearer key-b"
	}
	for _, c := range []struct {
		name, to string
		kept     bool
	}{{"same origin", o.home + "/next", true}, {"host", o.mapped + "/next", false}, {"port", o.other + "/next", false}} {
		for _, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			o.route(status, c.to)
			response, err := Send(context.Background(), nil, http.MethodPost, o.home+"/start", []byte("audio-a"), keys, 10*time.Second)
			if err != nil {
				t.Fatalf("%s %d: %v", c.name, status, err)
			}
			failure := Failed(response)
			if failure == nil {
				response.Body.Close()
			}
			hops := o.taken()
			if len(hops) == 0 || hops[0].body != "audio-a" || !keyed(hops[0]) {
				t.Fatalf("%s %d: the first request came in the form %+v", c.name, status, hops)
			}
			refused, isStatus := errors.AsType[*StatusError](failure)
			bodied := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
			switch {
			case c.kept && bodied:
				if failure != nil || len(hops) != 2 || hops[1].method != http.MethodPost || hops[1].body != "audio-a" || !keyed(hops[1]) {
					t.Errorf("%s %d: the redirect on the origin came to %+v: %v", c.name, status, hops, failure)
				}
			case bodied:
				if !isStatus || refused.Status != status || refused.Location != c.to || len(hops) != 1 ||
					!strings.Contains(failure.Error(), "Redirect Error") || !strings.Contains(failure.Error(), c.to+" on another origin") {
					t.Errorf("%s %d: the post bound for another origin came to %+v: %v", c.name, status, hops, failure)
				}
			case failure != nil || len(hops) != 2 || hops[1].method != http.MethodGet || hops[1].body != "":
				t.Errorf("%s %d: the redirect came to %+v: %v", c.name, status, hops, failure)
			case keyed(hops[1]) != c.kept:
				t.Errorf("%s %d: the redirect came in the form %+v", c.name, status, hops[1])
			case !c.kept && (hops[1].header.Get("xi-api-key") != "" || hops[1].header.Get("Authorization") != "" || hops[1].referer != ""):
				t.Errorf("%s %d: the other origin got a credential: %+v", c.name, status, hops[1])
			}
		}
	}
	// A redirect without an address is a failure without a redirect address
	o.route(http.StatusMultipleChoices, "")
	response, err := Send(context.Background(), nil, http.MethodPost, o.home+"/start", []byte("audio-a"), keys, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	refused, isStatus := errors.AsType[*StatusError](Failed(response))
	if !isStatus || refused.Status != http.StatusMultipleChoices || refused.Location != "" ||
		!strings.HasPrefix(refused.Error(), "300 Redirect Error: Multiple Choices for url: "+o.home+"/start") {
		t.Errorf("a redirect without an address failed with %v", refused)
	}
}

// speechHop is one request that a test server took
type speechHop struct {
	method, path, referer, body string
	header                      http.Header
}

// speechOrigins serves one handler at three loopback addresses: home, mapped (the home port under its IPv4-mapped IPv6 host, another
// host on the same port) and other (a second port). /start answers the routed redirect, and every other path answers {}
type speechOrigins struct {
	home, mapped, other string

	mu     sync.Mutex
	status int
	to     string
	hops   []speechHop
}

// serveSpeech starts the two test servers on loopback
func serveSpeech(t *testing.T) *speechOrigins {
	t.Helper()
	o := &speechOrigins{}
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

// route sets the redirect status and address, and forgets the requests taken so far. An empty address answers the status without a
// Location
func (o *speechOrigins) route(status int, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.to, o.hops = status, to, nil
}

// taken returns the requests that the servers took since the last route
func (o *speechOrigins) taken() []speechHop {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.hops)
}

func (o *speechOrigins) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	o.mu.Lock()
	o.hops = append(o.hops, speechHop{method: r.Method, path: r.URL.Path, referer: r.Referer(), body: string(body), header: r.Header.Clone()})
	status, to := o.status, o.to
	o.mu.Unlock()
	if r.URL.Path == "/start" {
		if to != "" {
			w.Header().Set("Location", to)
		}
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}
