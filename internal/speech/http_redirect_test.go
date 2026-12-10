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

// TestSendKeepsTheKeyOnItsOrigin verifies that Send forwards credential headers and request bodies only on same-origin
// redirects (307/308), stops cross-origin 307/308 redirects with a *StatusError, and strips body/credentials/Referer on 302/303.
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
				t.Fatalf("%s %d: unexpected initial request %+v", c.name, status, hops)
			}
			refused, isStatus := errors.AsType[*StatusError](failure)
			bodied := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
			switch {
			case c.kept && bodied:
				if failure != nil || len(hops) != 2 || hops[1].method != http.MethodPost || hops[1].body != "audio-a" || !keyed(hops[1]) {
					t.Errorf("%s %d: same-origin redirect hops = %+v, err = %v", c.name, status, hops, failure)
				}
			case bodied:
				if !isStatus || refused.Status != status || refused.Location != c.to || len(hops) != 1 ||
					!strings.Contains(failure.Error(), "Redirect Error") || !strings.Contains(failure.Error(), c.to+" on another origin") {
					t.Errorf("%s %d: cross-origin bodied redirect hops = %+v, err = %v", c.name, status, hops, failure)
				}
			case failure != nil || len(hops) != 2 || hops[1].method != http.MethodGet || hops[1].body != "":
				t.Errorf("%s %d: redirect hops = %+v, err = %v", c.name, status, hops, failure)
			case keyed(hops[1]) != c.kept:
				t.Errorf("%s %d: unexpected redirect credential state: %+v", c.name, status, hops[1])
			case !c.kept && (hops[1].header.Get("xi-api-key") != "" || hops[1].header.Get("Authorization") != "" || hops[1].referer != ""):
				t.Errorf("%s %d: leaked credential or Referer to other origin: %+v", c.name, status, hops[1])
			}
		}
	}
	// A redirect without a Location header fails with an empty Location field.
	o.route(http.StatusMultipleChoices, "")
	response, err := Send(context.Background(), nil, http.MethodPost, o.home+"/start", []byte("audio-a"), keys, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	refused, isStatus := errors.AsType[*StatusError](Failed(response))
	if !isStatus || refused.Status != http.StatusMultipleChoices || refused.Location != "" ||
		!strings.HasPrefix(refused.Error(), "300 Redirect Error: Multiple Choices for url: "+o.home+"/start") {
		t.Errorf("redirect without Location failed with %v", refused)
	}
}

// speechHop records a single HTTP request received by a test server.
type speechHop struct {
	method, path, referer, body string
	header                      http.Header
}

// speechOrigins serves one handler across three loopback URLs: home, mapped (IPv4-mapped IPv6 on the same port), and other (different port).
type speechOrigins struct {
	home, mapped, other string

	mu     sync.Mutex
	status int
	to     string
	hops   []speechHop
}

// serveSpeech starts the two loopback test servers.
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

// route configures the redirect status and target for /start and clears recorded hops.
func (o *speechOrigins) route(status int, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.to, o.hops = status, to, nil
}

// taken returns the requests recorded since the last route call.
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
