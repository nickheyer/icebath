package generation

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
)

// TestAFailureIsSaidAsWritten checks that a failure shows the address start that a setting writes with a reference in the written form
func TestAFailureIsSaidAsWritten(t *testing.T) {
	failure := &Failure{Kind: "request", Error: `OpenRouter request failed: Post "https://10.1.2.3/v1/images": connect: refused`,
		Message: "at https://10.1.2.3/v1"}
	said := failure.Said("https://10.1.2.3/v1", "${ROUTER}")
	if said.Error != `OpenRouter request failed: Post "${ROUTER}/images": connect: refused` || said.Message != "at ${ROUTER}" {
		t.Fatalf("the failure says %+v", said)
	}
	if failure.Said("https://10.1.2.3/v1", "https://10.1.2.3/v1") != failure {
		t.Fatal("an address written as it is changed the failure")
	}
	var none *Failure
	if none.Said("a", "b") != nil {
		t.Fatal("no failure became one")
	}
}

// secrets are the synthetic credential headers that every test request sends
var secrets = map[string]string{"Authorization": "Bearer key-a", "X-Api-Key": "key-b"}

// TestPostKeepsTheKeyOnItsOrigin checks that Post sends the key headers and the body to the first address and to a 307 on the same
// origin, that a 307 or 308 to another port or host ends as a failure before the other server gets anything, and that a 302 or 303 to
// another origin reaches it as a GET without the body, the key headers and the Referer
func TestPostKeepsTheKeyOnItsOrigin(t *testing.T) {
	o := serve(t)
	none := func(string) string { return "" }
	payload := map[string]string{"prompt": "words"}
	for _, c := range o.cases() {
		for _, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
			o.route(status, c.to)
			reply, failure := Post(context.Background(), none, o.home+"/start?key=query-a", secrets, payload, 10*time.Second, 10*time.Second,
				"Test", nil)
			hops := o.taken()
			if len(hops) == 0 || hops[0].body != `{"prompt":"words"}` || !carries(hops[0]) || hops[0].query.Get("key") != "query-a" {
				t.Fatalf("%s %d: the first request came in the form %+v", c.name, status, hops)
			}
			bodied := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
			switch {
			case c.kept && bodied:
				if failure != nil || len(hops) != 2 || hops[1].method != http.MethodPost || hops[1].body != hops[0].body || !carries(hops[1]) {
					t.Errorf("%s %d: the redirect on the origin came to %+v: %+v", c.name, status, hops, failure)
				}
			case bodied:
				if reply != nil || failure == nil || failure.Kind != "http" || failure.Status != status || len(hops) != 1 ||
					!strings.Contains(failure.Message, "redirected the request to "+c.to+" on another origin") ||
					strings.Contains(failure.Error, "query-a") {
					t.Errorf("%s %d: the post bound for another origin answered %v and %+v after %+v", c.name, status, reply, failure, hops)
				}
			case failure != nil || len(hops) != 2 || hops[1].method != http.MethodGet || hops[1].body != "":
				t.Errorf("%s %d: the redirect came to %+v: %+v", c.name, status, hops, failure)
			case !c.kept && (leaks(hops[1]) || hops[1].query.Has("key")):
				t.Errorf("%s %d: the other origin got a credential: %+v", c.name, status, hops[1])
			}
		}
	}
	// A redirect without an address is a failure and never a reply
	o.route(http.StatusMultipleChoices, "")
	if reply, failure := Post(context.Background(), none, o.home+"/start", secrets, payload, 10*time.Second, 10*time.Second, "Test",
		nil); reply != nil || failure == nil || failure.Status != http.StatusMultipleChoices {
		t.Errorf("a redirect without an address answered %v and %+v", reply, failure)
	}
}

// TestGetKeepsTheKeyOnItsOrigin checks that Get sends the key headers to a redirect on the same origin only, and that a redirect
// without an address is an error
func TestGetKeepsTheKeyOnItsOrigin(t *testing.T) {
	o := serve(t)
	none := func(string) string { return "" }
	for _, c := range o.cases() {
		o.route(http.StatusFound, c.to)
		reply, err := Get(context.Background(), none, o.home+"/start?key=query-a", secrets, 10*time.Second)
		hops := o.taken()
		if err != nil || reply == nil || len(hops) != 2 || !carries(hops[0]) {
			t.Fatalf("%s: the call answered %v after %+v: %v", c.name, reply, hops, err)
		}
		if c.kept != carries(hops[1]) || c.kept != (hops[1].query.Get("key") == "query-a") || !c.kept && leaks(hops[1]) {
			t.Errorf("%s: the redirect came in the form %+v", c.name, hops[1])
		}
	}
	o.route(http.StatusMultipleChoices, "")
	if reply, err := Get(context.Background(), none, o.home+"/start", secrets, 10*time.Second); reply != nil || err == nil ||
		!strings.HasPrefix(err.Error(), "HTTP 300") {
		t.Errorf("a redirect without an address answered %v: %v", reply, err)
	}
}

// carries reports whether the hop has every synthetic credential header
func carries(h hop) bool {
	for name, value := range secrets {
		if h.header.Get(name) != value {
			return false
		}
	}
	return true
}

// leaks reports whether the hop has a synthetic credential header or a Referer
func leaks(h hop) bool {
	for name := range secrets {
		if h.header.Get(name) != "" {
			return true
		}
	}
	return h.referer != ""
}

// hop is one request that a test server took
type hop struct {
	method, host, path, referer, body string
	header                            http.Header
	query                             url.Values
}

// redirect is one redirect target, and whether the first request's credentials may follow it
type redirect struct {
	name, to string
	kept     bool
}

// origins serves one handler at three loopback addresses: home, mapped (the home port under its IPv4-mapped IPv6 host, another host on
// the same port) and other (a second port). /start and every path under /v1/ answer the routed redirect with the request query passed
// along, and every other path answers {}
type origins struct {
	home, mapped, other string

	mu     sync.Mutex
	status int
	to     string
	hops   []hop
}

// serve starts the two test servers on loopback
func serve(t *testing.T) *origins {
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

// cases returns a redirect on the same origin, one to another host on the same port and one to another port
func (o *origins) cases() []redirect {
	return []redirect{{"same origin", o.home + "/next", true}, {"host", o.mapped + "/next", false}, {"port", o.other + "/next", false}}
}

// route sets the redirect status and address, and forgets the requests taken so far. An empty address answers the status without a
// Location
func (o *origins) route(status int, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.to, o.hops = status, to, nil
}

// taken returns the requests that the servers took since the last route
func (o *origins) taken() []hop {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.hops)
}

func (o *origins) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	o.mu.Lock()
	o.hops = append(o.hops, hop{method: r.Method, host: r.Host, path: r.URL.Path, referer: r.Referer(), body: string(body),
		header: r.Header.Clone(), query: r.URL.Query()})
	status, to := o.status, o.to
	o.mu.Unlock()
	if r.URL.Path == "/start" || strings.HasPrefix(r.URL.Path, "/v1/") {
		if to != "" && r.URL.RawQuery != "" {
			w.Header().Set("Location", to+"?"+r.URL.RawQuery)
		} else if to != "" {
			w.Header().Set("Location", to)
		}
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}
