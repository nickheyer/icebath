package models

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// bouncedHop records a single HTTP request received by a test loopback server.
type bouncedHop struct {
	server, method, path, body string
	query                      url.Values
	header                     http.Header
}

// bouncing runs two loopback test servers representing distinct origins with configured redirect rules.
type bouncing struct {
	home, away *httptest.Server
	mu         sync.Mutex
	legs       map[string]bounceLeg
	took       []bouncedHop
}

// bounceLeg defines the redirect status code and Location target for a route.
type bounceLeg struct {
	status int
	to     string
}

// newBouncing starts the home and away test servers with redirect routes for same-origin and cross-origin tests.
func newBouncing(t *testing.T) *bouncing {
	t.Helper()
	b := &bouncing{}
	b.home = httptest.NewServer(b)
	t.Cleanup(b.home.Close)
	b.away = httptest.NewServer(b)
	t.Cleanup(b.away.Close)
	home, away := strings.TrimPrefix(b.home.URL, "http://"), strings.TrimPrefix(b.away.URL, "http://")
	b.mu.Lock()
	b.legs = map[string]bounceLeg{home + "/stay": {http.StatusFound, "/kept?key=secret-a"},
		home + "/start": {http.StatusFound, b.away.URL + "/next?key=secret-a&q=words"},
		home + "/leave": {http.StatusFound, b.away.URL + "/bounce"}, away + "/bounce": {http.StatusFound, b.home.URL + "/back?key=secret-a"},
		home + "/post": {http.StatusTemporaryRedirect, b.away.URL + "/posted"}, home + "/route": {http.StatusFound, b.away.URL + "/routed"}}
	b.mu.Unlock()
	return b
}

func (b *bouncing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.took = append(b.took, bouncedHop{server: r.Host, method: r.Method, path: r.URL.Path, body: string(body), query: r.URL.Query(),
		header: r.Header.Clone()})
	leg, ok := b.legs[r.Host+r.URL.Path]
	b.mu.Unlock()
	if ok {
		w.Header().Set("Location", leg.to)
		w.WriteHeader(leg.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}

// take returns and clears recorded request hops.
func (b *bouncing) take() []bouncedHop {
	b.mu.Lock()
	defer b.mu.Unlock()
	taken := b.took
	b.took = nil
	return taken
}

// bouncedConfig creates a test config with a relay provider that injects a query key.
func bouncedConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(providerconfig.Key+".relay."+providerconfig.ExtraQuery, map[string]any{"key": "secret-b"}); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// keyed defines credential and Accept headers sent on test requests.
var keyed = map[string]string{"Authorization": "Bearer token-a", "X-Api-Key": "key-a", "Accept": "application/json"}

// clean reports whether a cross-origin hop stripped credential, route, and Referer headers while keeping Accept.
func clean(hop bouncedHop) bool {
	return hop.header.Get("Authorization") == "" && hop.header.Get("X-Api-Key") == "" && hop.header.Get("X-Route") == "" &&
		hop.header.Get("Referer") == "" && !hop.query.Has("key") && hop.header.Get("Accept") == "application/json"
}

// TestSendKeepsCredentialsOnTheOrigin verifies that same-origin redirects preserve credentials while cross-origin redirects strip them.
func TestSendKeepsCredentialsOnTheOrigin(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	if _, err := GetJSON(context.Background(), cfg, b.home.URL+"/stay?key=secret-a", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops := b.take()
	if len(hops) != 2 || hops[1].path != "/kept" {
		t.Fatalf("unexpected request hops: %+v", hops)
	}
	for i, hop := range hops {
		if hop.header.Get("Authorization") != "Bearer token-a" || hop.header.Get("X-Api-Key") != "key-a" || hop.query.Get("key") != "secret-a" {
			t.Errorf("same-origin hop %d had query %v and headers %v", i, hop.query, hop.header)
		}
	}
	if _, err := GetJSON(context.Background(), cfg, b.home.URL+"/start?key=secret-a", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops = b.take()
	if len(hops) != 2 || hops[1].path != "/next" {
		t.Fatalf("unexpected request hops: %+v", hops)
	}
	if !clean(hops[1]) || hops[1].query.Get("q") != "words" {
		t.Errorf("cross-origin hop had query %v and headers %v", hops[1].query, hops[1].header)
	}
}

// TestSendNeverBringsCredentialsBack verifies that redirecting back to the original origin never restores stripped credentials.
func TestSendNeverBringsCredentialsBack(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	if _, err := GetJSON(context.Background(), cfg, b.home.URL+"/leave?key=secret-a", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops := b.take()
	if len(hops) != 3 || hops[2].server != strings.TrimPrefix(b.home.URL, "http://") || hops[2].path != "/back" {
		t.Fatalf("unexpected request hops: %+v", hops)
	}
	for i, hop := range hops[1:] {
		if !clean(hop) {
			t.Errorf("hop %d after leaving origin had query %v and headers %v", i+1, hop.query, hop.header)
		}
	}
}

// TestSendStopsTheBodyOffTheOrigin verifies that a cross-origin 307 redirect stops before resending the body or credentials.
func TestSendStopsTheBodyOffTheOrigin(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	_, err := Request(context.Background(), cfg, http.MethodPost, b.home.URL+"/post", keyed, []byte(`{"secret":"body-a"}`), 5*time.Second)
	if Status(err) != http.StatusTemporaryRedirect {
		t.Errorf("unexpected error: %v", err)
	}
	if hops := b.take(); len(hops) != 1 || hops[0].body != `{"secret":"body-a"}` {
		t.Errorf("unexpected request hops: %+v", hops)
	}
}

// TestProbeWithoutFollowAnswersTheRedirect verifies that ProbeGet with follow=false returns the redirect status after one hop.
func TestProbeWithoutFollowAnswersTheRedirect(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	status, _, ok, err := ProbeGet(context.Background(), cfg, b.home.URL+"/start", keyed, 5*time.Second, false)
	if err != nil || ok || status != http.StatusFound {
		t.Errorf("ProbeGet = (%d, %v, %v), want (302, false, nil)", status, ok, err)
	}
	if hops := b.take(); len(hops) != 1 {
		t.Errorf("unexpected request hops: %+v", hops)
	}
}

// TestRoutedCarriesTheRouteOnlyToItsOrigin verifies that route headers and query parameters are sent only to the route origin.
func TestRoutedCarriesTheRouteOnlyToItsOrigin(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	ctx := Routed(context.Background(), cfg, provider.Route{BaseURL: b.home.URL, Provider: "relay", Headers: map[string]string{"X-Route": "route-a"}})
	if _, err := GetJSON(ctx, cfg, b.home.URL+"/route", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops := b.take()
	if len(hops) != 2 {
		t.Fatalf("unexpected request hops: %+v", hops)
	}
	if hops[0].header.Get("X-Route") != "route-a" || hops[0].query.Get("key") != "secret-b" {
		t.Errorf("route origin hop had query %v and headers %v", hops[0].query, hops[0].header)
	}
	if !clean(hops[1]) {
		t.Errorf("cross-origin hop had query %v and headers %v", hops[1].query, hops[1].header)
	}
}
