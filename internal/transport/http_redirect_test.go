package transport

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// listened records one HTTP request received by a loopback test server.
type listened struct {
	server, path string
	query        url.Values
	header       http.Header
}

// loopbacks runs two loopback servers on distinct origins, redirecting configured paths with 302.
type loopbacks struct {
	home, away *httptest.Server
	mu         sync.Mutex
	bounce     map[string]string
	took       []listened
}

// newLoopbacks starts home and away servers: /stay -> /kept on home, /start -> away/next,
// and /leave -> away/bounce -> home/back.
func newLoopbacks(t *testing.T) *loopbacks {
	t.Helper()
	l := &loopbacks{}
	l.home = httptest.NewServer(l)
	t.Cleanup(l.home.Close)
	l.away = httptest.NewServer(l)
	t.Cleanup(l.away.Close)
	home, away := strings.TrimPrefix(l.home.URL, "http://"), strings.TrimPrefix(l.away.URL, "http://")
	l.mu.Lock()
	l.bounce = map[string]string{home + "/stay": "/kept", home + "/start": l.away.URL + "/next", home + "/leave": l.away.URL + "/bounce",
		away + "/bounce": l.home.URL + "/back"}
	l.mu.Unlock()
	return l
}

func (l *loopbacks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	l.took = append(l.took, listened{server: r.Host, path: r.URL.Path, query: r.URL.Query(), header: r.Header.Clone()})
	to, ok := l.bounce[r.Host+r.URL.Path]
	l.mu.Unlock()
	if ok {
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// take returns and clears recorded server requests.
func (l *loopbacks) take() []listened {
	l.mu.Lock()
	defer l.mu.Unlock()
	taken := l.took
	l.took = nil
	return taken
}

// relaySettings configures a test provider with synthetic key secret-a in extra_query.
func relaySettings(t *testing.T) config.View {
	t.Helper()
	cfg := config.New(t.TempDir())
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(providerconfig.Key+".relay."+providerconfig.ExtraQuery, map[string]any{"key": "secret-a"}); err != nil {
		t.Fatal(err)
	}
	return cfg.View(providerconfig.Key).View("relay")
}

// getThrough sends a GET request with auth, API key, Referer, and Accept headers and returns the status code.
func getThrough(t *testing.T, client *http.Client, address, authorization string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("X-Api-Key", "key-a")
	req.Header.Set("Referer", "https://app.example.test/page?token=ref-a")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// bare reports whether a hop stripped credentials while keeping the Accept header.
func bare(hop listened) bool {
	return hop.header.Get("Authorization") == "" && hop.header.Get("X-Api-Key") == "" && hop.header.Get("Referer") == "" &&
		!hop.query.Has("key") && hop.header.Get("Accept") == "application/json"
}

// TestProviderClientsKeepCredentialsOnTheOrigin verifies that same-origin redirects keep credentials
// while cross-origin redirects (including chains returning to the original host) strip them.
func TestProviderClientsKeepCredentialsOnTheOrigin(t *testing.T) {
	settings := relaySettings(t)
	pool := &Pool{}
	clients := map[string]*http.Client{"Client": pool.Client(settings, 5*time.Second, true), "Plain": pool.Plain(settings, 5*time.Second, true)}
	for name, client := range clients {
		l := newLoopbacks(t)
		home := strings.TrimPrefix(l.home.URL, "http://")
		if status := getThrough(t, client, l.home.URL+"/stay", "Bearer token-a"); status != http.StatusOK {
			t.Fatalf("%s: same-origin redirect returned %d", name, status)
		}
		hops := l.take()
		if len(hops) != 2 || hops[1].path != "/kept" {
			t.Fatalf("%s: unexpected hops: %+v", name, hops)
		}
		for i, hop := range hops {
			if hop.query.Get("key") != "secret-a" || hop.header.Get("Authorization") != "Bearer token-a" || hop.header.Get("X-Api-Key") != "key-a" {
				t.Errorf("%s: hop %d on same origin got %s with %v and %v", name, i, hop.path, hop.query, hop.header)
			}
		}

		getThrough(t, client, l.home.URL+"/start", "Bearer token-a")
		hops = l.take()
		if len(hops) != 2 || hops[1].path != "/next" {
			t.Fatalf("%s: unexpected hops: %+v", name, hops)
		}
		if hops[0].query.Get("key") != "secret-a" || hops[0].header.Get("Authorization") != "Bearer token-a" {
			t.Errorf("%s: initial hop got %v and %v", name, hops[0].query, hops[0].header)
		}
		if !bare(hops[1]) {
			t.Errorf("%s: cross-origin hop leaked credentials: %v %v", name, hops[1].query, hops[1].header)
		}

		getThrough(t, client, l.home.URL+"/leave", "Bearer token-a")
		hops = l.take()
		if len(hops) != 3 || hops[2].server != home || hops[2].path != "/back" {
			t.Fatalf("%s: unexpected hops: %+v", name, hops)
		}
		for i, hop := range hops[1:] {
			if !bare(hop) {
				t.Errorf("%s: hop %d after leaving origin leaked credentials: %v %v", name, i+1, hop.query, hop.header)
			}
		}
	}
}

// TestProviderClientsLeaveSignedRequestsUnchanged verifies that AWS-signed requests skip query parameters
// on the initial origin and strip the signature on cross-origin redirects.
func TestProviderClientsLeaveSignedRequestsUnchanged(t *testing.T) {
	l := newLoopbacks(t)
	getThrough(t, (&Pool{}).Client(relaySettings(t), 5*time.Second, true), l.home.URL+"/start", "AWS4-HMAC-SHA256 Credential=synthetic-a")
	hops := l.take()
	if len(hops) != 2 {
		t.Fatalf("unexpected hops: %+v", hops)
	}
	if hops[0].query.Has("key") || !strings.HasPrefix(hops[0].header.Get("Authorization"), "AWS4-") {
		t.Errorf("signed request got unexpected query/headers: %v %v", hops[0].query, hops[0].header)
	}
	if !bare(hops[1]) {
		t.Errorf("cross-origin hop leaked credentials: %v %v", hops[1].query, hops[1].header)
	}
}

// TestProviderClientsWithoutFollowAnswerTheRedirect checks that follow=false returns the redirect without following it.
func TestProviderClientsWithoutFollowAnswerTheRedirect(t *testing.T) {
	l := newLoopbacks(t)
	status := getThrough(t, (&Pool{}).Client(relaySettings(t), 5*time.Second, false), l.home.URL+"/start", "Bearer token-a")
	if hops := l.take(); status != http.StatusFound || len(hops) != 1 || hops[0].query.Get("key") != "secret-a" {
		t.Errorf("client returned status %d with hops %+v", status, hops)
	}
}

// TestStrayed verifies origin tracking across redirect chains, including returning to the origin or missing origins.
func TestStrayed(t *testing.T) {
	hop := func(address string, before *http.Request) *http.Request {
		req, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if before != nil {
			req.Response = &http.Response{Request: before}
		}
		return req
	}
	first := hop("https://api.example.test/v1", nil)
	same := hop("https://API.example.test:443/v2", first)
	away := hop("https://other.example.test/v1", first)
	back := hop("https://api.example.test/v3", hop("http://api.example.test/v1", first))
	// Port 99999 parses in Go URLs, but httpx.BaseOrigin rejects it as invalid.
	unaddressed := hop("https://api.example.test:99999/v2", hop("https://api.example.test:99999/v1", nil))
	for name, c := range map[string]struct {
		request *http.Request
		want    bool
	}{"first": {first, false}, "same": {same, false}, "away": {away, true}, "back": {back, true}, "unaddressed": {unaddressed, true}} {
		if got := strayed(c.request); got != c.want {
			t.Errorf("%s: strayed = %v, want %v", name, got, c.want)
		}
	}
}
