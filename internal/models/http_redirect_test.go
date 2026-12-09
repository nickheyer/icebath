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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// bouncedHop is one request that a loopback server took: the server host, the method, the path, the query, the headers and the body
type bouncedHop struct {
	server, method, path, body string
	query                      url.Values
	header                     http.Header
}

// bouncing is two loopback servers on two ports, so the servers are two origins. A request to a server host and path in legs gets the
// redirect there, and every other request gets an empty JSON object
type bouncing struct {
	home, away *httptest.Server
	mu         sync.Mutex
	legs       map[string]bounceLeg
	took       []bouncedHop
}

// bounceLeg is the status and the Location for one redirect
type bounceLeg struct {
	status int
	to     string
}

// newBouncing starts the two servers. On the home server, /stay redirects to /kept, /start and /route redirect to the away server, /leave
// redirects to the away server and back to /back, and /post answers a 307 to the away server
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

// take returns the requests that the servers took and forgets them
func (b *bouncing) take() []bouncedHop {
	b.mu.Lock()
	defer b.mu.Unlock()
	taken := b.took
	b.took = nil
	return taken
}

// bouncedConfig returns settings for a profile with the provider relay, which adds the synthetic key secret-b to its query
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

// keyed are the credential headers and the headers that describe the request, which every request in these tests sends
var keyed = map[string]string{"Authorization": "Bearer token-a", "X-Api-Key": "key-a", "Accept": "application/json"}

// clean reports whether a request after the chain left the origin went without every credential: no Authorization, no API key, no route
// header, no Referer and no key in the query, with the Accept header kept
func clean(hop bouncedHop) bool {
	return hop.header.Get("Authorization") == "" && hop.header.Get("X-Api-Key") == "" && hop.header.Get("X-Route") == "" &&
		hop.header.Get("Referer") == "" && !hop.query.Has("key") && hop.header.Get("Accept") == "application/json"
}

// TestSendKeepsCredentialsOnTheOrigin checks that a redirect on the origin keeps the credential headers, and that a redirect to another
// port loses them with the Referer and the repeated query key and keeps the other query pairs
func TestSendKeepsCredentialsOnTheOrigin(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	if _, err := GetJSON(context.Background(), cfg, b.home.URL+"/stay?key=secret-a", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops := b.take()
	if len(hops) != 2 || hops[1].path != "/kept" {
		t.Fatalf("the servers took %+v", hops)
	}
	for i, hop := range hops {
		if hop.header.Get("Authorization") != "Bearer token-a" || hop.header.Get("X-Api-Key") != "key-a" || hop.query.Get("key") != "secret-a" {
			t.Errorf("request %d on the origin went with %v and %v", i, hop.query, hop.header)
		}
	}
	if _, err := GetJSON(context.Background(), cfg, b.home.URL+"/start?key=secret-a", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops = b.take()
	if len(hops) != 2 || hops[1].path != "/next" {
		t.Fatalf("the servers took %+v", hops)
	}
	if !clean(hops[1]) || hops[1].query.Get("q") != "words" {
		t.Errorf("the server on the other port got %v and %v", hops[1].query, hops[1].header)
	}
}

// TestSendNeverBringsCredentialsBack checks that a chain that leaves the origin and comes back has no credential on its return
func TestSendNeverBringsCredentialsBack(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	if _, err := GetJSON(context.Background(), cfg, b.home.URL+"/leave?key=secret-a", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops := b.take()
	if len(hops) != 3 || hops[2].server != strings.TrimPrefix(b.home.URL, "http://") || hops[2].path != "/back" {
		t.Fatalf("the servers took %+v", hops)
	}
	for i, hop := range hops[1:] {
		if !clean(hop) {
			t.Errorf("request %d after the chain left the origin got %v and %v", i+1, hop.query, hop.header)
		}
	}
}

// TestSendStopsTheBodyOffTheOrigin checks that a 307 to another port ends the chain with the redirect as the answer, so the body and the
// credentials never reach the other server
func TestSendStopsTheBodyOffTheOrigin(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	_, err := Request(context.Background(), cfg, http.MethodPost, b.home.URL+"/post", keyed, []byte(`{"secret":"body-a"}`), 5*time.Second)
	if Status(err) != http.StatusTemporaryRedirect {
		t.Errorf("the request ended with %v", err)
	}
	if hops := b.take(); len(hops) != 1 || hops[0].body != `{"secret":"body-a"}` {
		t.Errorf("the servers took %+v", hops)
	}
}

// TestProbeWithoutFollowAnswersTheRedirect checks that a probe without follow answers the redirect after one request
func TestProbeWithoutFollowAnswersTheRedirect(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	status, _, ok, err := ProbeGet(context.Background(), cfg, b.home.URL+"/start", keyed, 5*time.Second, false)
	if err != nil || ok || status != http.StatusFound {
		t.Errorf("the probe answered %d, %v, %v", status, ok, err)
	}
	if hops := b.take(); len(hops) != 1 {
		t.Errorf("the servers took %+v", hops)
	}
}

// TestRoutedCarriesTheRouteOnlyToItsOrigin checks that the route headers and the provider Query parameters reach the route origin, and that
// a redirect to another port gets neither
func TestRoutedCarriesTheRouteOnlyToItsOrigin(t *testing.T) {
	b, cfg := newBouncing(t), bouncedConfig(t)
	ctx := Routed(context.Background(), cfg, provider.Route{BaseURL: b.home.URL, Provider: "relay", Headers: map[string]string{"X-Route": "route-a"}})
	if _, err := GetJSON(ctx, cfg, b.home.URL+"/route", 5*time.Second, keyed); err != nil {
		t.Fatal(err)
	}
	hops := b.take()
	if len(hops) != 2 {
		t.Fatalf("the servers took %+v", hops)
	}
	if hops[0].header.Get("X-Route") != "route-a" || hops[0].query.Get("key") != "secret-b" {
		t.Errorf("the route origin got %v and %v", hops[0].query, hops[0].header)
	}
	if !clean(hops[1]) {
		t.Errorf("the server on the other port got %v and %v", hops[1].query, hops[1].header)
	}
}
