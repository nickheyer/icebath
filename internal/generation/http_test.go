package generation

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAFailureIsSaidAsWritten verifies Said replaces expanded base URLs with their written env var reference.
func TestAFailureIsSaidAsWritten(t *testing.T) {
	failure := &Failure{Kind: "request", Error: `OpenRouter request failed: Post "https://10.1.2.3/v1/images": connect: refused`,
		Message: "at https://10.1.2.3/v1"}
	said := failure.Said("https://10.1.2.3/v1", "${ROUTER}")
	if said.Error != `OpenRouter request failed: Post "${ROUTER}/images": connect: refused` || said.Message != "at ${ROUTER}" {
		t.Fatalf("Said() = %+v", said)
	}
	if failure.Said("https://10.1.2.3/v1", "https://10.1.2.3/v1") != failure {
		t.Fatal("Said() should return receiver unchanged when used == shown")
	}
	var none *Failure
	if none.Said("a", "b") != nil {
		t.Fatal("nil Failure.Said() should return nil")
	}
}

// secrets are synthetic credential headers used in redirect tests.
var secrets = map[string]string{"Authorization": "Bearer key-a", "X-Api-Key": "key-b"}

// TestPostKeepsTheKeyOnItsOrigin verifies Post sends credentials only to the initial origin, rejects cross-origin 307/308 redirects, and strips credentials on cross-origin 302/303 redirects.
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
				t.Fatalf("%s %d: unexpected initial request: %+v", c.name, status, hops)
			}
			bodied := status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect
			switch {
			case c.kept && bodied:
				if failure != nil || len(hops) != 2 || hops[1].method != http.MethodPost || hops[1].body != hops[0].body || !carries(hops[1]) {
					t.Errorf("%s %d: unexpected same-origin redirect: %+v, failure=%+v", c.name, status, hops, failure)
				}
			case bodied:
				if reply != nil || failure == nil || failure.Kind != "http" || failure.Status != status || len(hops) != 1 ||
					!strings.Contains(failure.Message, "redirected to cross-origin URL "+c.to) ||
					strings.Contains(failure.Error, "query-a") {
					t.Errorf("%s %d: cross-origin redirect returned reply=%v failure=%+v after %+v", c.name, status, reply, failure, hops)
				}
			case failure != nil || len(hops) != 2 || hops[1].method != http.MethodGet || hops[1].body != "":
				t.Errorf("%s %d: unexpected redirect hops=%+v failure=%+v", c.name, status, hops, failure)
			case !c.kept && (leaks(hops[1]) || hops[1].query.Has("key")):
				t.Errorf("%s %d: cross-origin redirect leaked credentials: %+v", c.name, status, hops[1])
			}
		}
	}
	// A redirect without a Location header must fail.
	o.route(http.StatusMultipleChoices, "")
	if reply, failure := Post(context.Background(), none, o.home+"/start", secrets, payload, 10*time.Second, 10*time.Second, "Test",
		nil); reply != nil || failure == nil || failure.Status != http.StatusMultipleChoices {
		t.Errorf("redirect without Location returned reply=%v failure=%+v", reply, failure)
	}
}

// TestGetKeepsTheKeyOnItsOrigin verifies Get strips credentials on cross-origin redirects and fails on unfollowed redirects.
func TestGetKeepsTheKeyOnItsOrigin(t *testing.T) {
	o := serve(t)
	none := func(string) string { return "" }
	for _, c := range o.cases() {
		o.route(http.StatusFound, c.to)
		reply, err := Get(context.Background(), none, o.home+"/start?key=query-a", secrets, 10*time.Second)
		hops := o.taken()
		if err != nil || reply == nil || len(hops) != 2 || !carries(hops[0]) {
			t.Fatalf("%s: Get returned reply=%v after %+v: %v", c.name, reply, hops, err)
		}
		if c.kept != carries(hops[1]) || c.kept != (hops[1].query.Get("key") == "query-a") || !c.kept && leaks(hops[1]) {
			t.Errorf("%s: unexpected redirect hop: %+v", c.name, hops[1])
		}
	}
	o.route(http.StatusMultipleChoices, "")
	if reply, err := Get(context.Background(), none, o.home+"/start", secrets, 10*time.Second); reply != nil || err == nil ||
		!strings.HasPrefix(err.Error(), "HTTP 300") {
		t.Errorf("redirect without Location returned reply=%v err=%v", reply, err)
	}
}

// carries reports whether h includes all synthetic credential headers.
func carries(h hop) bool {
	for name, value := range secrets {
		if h.header.Get(name) != value {
			return false
		}
	}
	return true
}

// leaks reports whether h includes any credential header or Referer.
func leaks(h hop) bool {
	for name := range secrets {
		if h.header.Get(name) != "" {
			return true
		}
	}
	return h.referer != ""
}

// hop records a single request received by the test server.
type hop struct {
	method, host, path, referer, body string
	header                            http.Header
	query                             url.Values
}

// redirect defines a redirect target and whether credentials should be forwarded.
type redirect struct {
	name, to string
	kept     bool
}

// origins serves test endpoints across three origins (home, mapped IPv6 loopback, and other port).
type origins struct {
	home, mapped, other string

	mu     sync.Mutex
	status int
	to     string
	hops   []hop
}

// serve starts the loopback test servers.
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

// cases returns redirect test cases covering same-origin, different host, and different port.
func (o *origins) cases() []redirect {
	return []redirect{{"same origin", o.home + "/next", true}, {"host", o.mapped + "/next", false}, {"port", o.other + "/next", false}}
}

// route configures the redirect status and target, and resets recorded requests.
func (o *origins) route(status int, to string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status, o.to, o.hops = status, to, nil
}

// taken returns a copy of recorded requests.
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

func TestIdleAndPostEnforceReplySizeLimit(t *testing.T) {
	if _, err := Idle(bytes.NewReader(make([]byte, 17)), time.Second, 16, nil); err == nil {
		t.Fatal("Idle allowed a body larger than most, want *TooLarge")
	} else if large, ok := errors.AsType[*TooLarge](err); !ok || large.Most != 16 {
		t.Fatalf("Idle error = %T (%v), want *TooLarge{Most: 16}", err, err)
	}
	if got, err := Idle(bytes.NewReader(make([]byte, 16)), time.Second, 16, nil); err != nil || len(got) != 16 {
		t.Fatalf("Idle at exact limit = %d bytes, %v, want 16, nil", len(got), err)
	}
	oversize := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := make([]byte, 1<<20)
		for range 65 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer oversize.Close()
	reply, failure := Post(context.Background(), func(string) string { return "" }, oversize.URL, nil, map[string]string{"prompt": "hi"},
		5*time.Second, 10*time.Second, "Stub", nil)
	if reply != nil || failure == nil || !strings.Contains(failure.Error, "The response exceeded the 64 MB limit.") {
		t.Fatalf("Post over 65 MiB returned reply=%v failure=%+v, want 64 MB limit error", reply, failure)
	}
}

func TestSaveRefusesOversizedPayloadWithoutLeavingAFile(t *testing.T) {
	job := cacher(t)
	oversized := make([]byte, stores()[Image].max+1)
	path, err := job.Save(Image, oversized, "big", "png")
	if err == nil || path != "" || !strings.Contains(err.Error(), "25MB cap") {
		t.Fatalf("Save above image cap = %q, %v, want 25MB cap error", path, err)
	}
	dir, err := Dir(job.Config, Image)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("image cache dir has %d files after refused Save, want 0", len(entries))
	}
}
