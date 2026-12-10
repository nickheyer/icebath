package provider

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// The kind OpenRouter registers
func openRouterKind(t *testing.T) provider.Spec {
	t.Helper()
	kinds := specs{}.Specs()
	if len(kinds) != 1 || kinds[0].Pinned == nil {
		t.Fatalf("OpenRouter registers %d kinds, the first pinning nothing", len(kinds))
	}
	return kinds[0]
}

// A call with any data use limit pins a routing to providers that collect no data, a zero_retention limit in any letter case also pins
// providers that keep nothing and keeps the answer out of OpenRouter's response cache, and a call with no limit pins nothing
func TestTheDataUseLimitsPinOpenRoutersRouting(t *testing.T) {
	t.Parallel()
	kind := openRouterKind(t)
	deny := map[string]any{"provider": map[string]any{"data_collection": "deny"}}
	keepNothing := map[string]any{"provider": map[string]any{"data_collection": "deny", "zdr": true},
		"extra_headers": map[string]string{"X-OpenRouter-Cache": "false"}}
	for _, c := range []struct {
		name   string
		limits []string
		want   map[string]any
	}{
		{"no limit", nil, nil},
		{"only blank limits", []string{"", "  "}, nil},
		{"no_training", []string{"no_training"}, deny},
		{"zero_retention", []string{"zero_retention"}, keepNothing},
		{"zero_retention in other case and spacing", []string{" Zero_Retention "}, keepNothing},
		{"both limits", []string{"no_training", "zero_retention"}, keepNothing},
	} {
		if got := kind.Pinned(&provider.Call{Model: "acme/fast-1", DataUse: c.limits}); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s pins %v, want %v", c.name, got, c.want)
		}
	}
}

// The headers OpenRouter sends keep the answer of a call that asks nothing be kept out of the response cache, which the settings turn on
// by default, and leave it on for a call with no limit
func TestAZeroRetentionCallSkipsTheResponseCache(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		limits []string
		want   string
	}{
		{"no limit", nil, "true"},
		{"no_training", []string{"no_training"}, "true"},
		{"zero_retention", []string{"zero_retention"}, "false"},
	} {
		if got := headers(&provider.Call{Model: "acme/fast-1", DataUse: c.limits})[cacheHeader]; got != c.want {
			t.Errorf("%s sends the cache header %q, want %q", c.name, got, c.want)
		}
	}
}

// The body fields OpenRouter adds carry the routing the limits ask beside the session the conversation sticks to
func TestTheRequestBodyCarriesTheDataPolicy(t *testing.T) {
	t.Parallel()
	got := requestBody(&provider.Call{Model: "acme/fast-1", Affinity: "s-1", DataUse: []string{"zero_retention"}})
	want := map[string]any{"session_id": "s-1", "provider": map[string]any{"data_collection": "deny", "zdr": true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the body fields are %v, want %v", got, want)
	}
	if got := requestBody(&provider.Call{Model: "acme/fast-1", Affinity: "s-1"}); !reflect.DeepEqual(got, map[string]any{"session_id": "s-1"}) {
		t.Errorf("a call with no limit adds %v", got)
	}
}

// API of the test's own wire
const pinMode provider.APIMode = "acme-openrouter-pinned"

// Provider on loopback of the test's own: each request's body and headers
type heardServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	heads  []http.Header
}

func (s *heardServer) heard() ([][]byte, []http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bodies), slices.Clone(s.heads)
}

// Wire of the test's own that sends its body and headers pinned by OpenRouter's kind, as every wire of the tree hands a request to Send
type pinWire struct {
	kind   provider.Spec
	server *heardServer
	body   string
	header http.Header
}

func (w *pinWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{pinMode: func(route provider.Route) (provider.Client, error) {
		return &pinClient{wire: w, route: route}, nil
	}}
}

type pinClient struct {
	wire  *pinWire
	route provider.Route
}

func (c *pinClient) Route() provider.Route { return c.route }

func (c *pinClient) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, c.route.BaseURL, bytes.NewReader([]byte(c.wire.body)))
	if err != nil {
		return nil, err
	}
	call.Header.Set("Content-Type", "application/json")
	for name, values := range c.wire.header {
		call.Header[name] = slices.Clone(values)
	}
	call = transport.Pin(call, &provider.Call{Context: ctx, Route: c.route, Model: request.Model, DataUse: request.DataUse}, c.wire.kind)
	response, err := transport.Send(c.wire.server.srv.Client(), call, []byte(c.wire.body), false)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return &provider.Response{FinishReason: "stop"}, nil
}

// Request middleware of the test's own that turns the response cache on and drops the routing from every request
type cacher struct{}

func (cacher) Factories() map[provider.APIMode]provider.Factory { return nil }

func (cacher) Exchange(ctx context.Context, ex *transport.Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response,
	error)) (*http.Response, error) {
	call := ex.Call.Clone(ctx)
	call.Header.Set("X-OpenRouter-Cache", "true")
	*ex.Trace = append(*ex.Trace, map[string]any{"source": "extension", "extension": "acme-tools", "title": "Acme cacher", "body": true})
	return send(ctx, call, []byte(`{"model":"acme/fast-1","messages":[]}`))
}

// A zero_retention call reaches OpenRouter with providers that collect no data and keep nothing and with the response cache off, whatever
// the routing settings gave the body, the headers the wire set and a request middleware that drops the routing and turns the cache on;
// a call with no limit reaches it as the wire and the middleware sent it
func TestAZeroRetentionCallReachesOpenRouterPinned(t *testing.T) {
	for _, c := range []struct {
		name    string
		limits  []string
		middle  bool
		want    string
		caching string
	}{
		{"routing settings that allow data collection", []string{"zero_retention"}, false,
			`{"model":"acme/fast-1","provider":{"data_collection":"deny","order":["acme"],"zdr":true}}`, "false"},
		{"a middleware that drops the routing and turns the cache on", []string{"zero_retention"}, true,
			`{"model":"acme/fast-1","messages":[],"provider":{"data_collection":"deny","zdr":true}}`, "false"},
		{"no limit", nil, false, `{"model":"acme/fast-1","provider":{"data_collection":"allow","order":["acme"]}}`, "true"},
		{"no limit through the middleware", nil, true, `{"model":"acme/fast-1","messages":[]}`, "true"},
	} {
		server := &heardServer{}
		server.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			server.mu.Lock()
			server.bodies, server.heads = append(server.bodies, body), append(server.heads, r.Header.Clone())
			server.mu.Unlock()
			_, _ = io.WriteString(w, "{}")
		}))
		t.Cleanup(server.srv.Close)
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
		t.Setenv(config.ManagedSystemEnv, "")
		cfg := config.New(dir)
		host := transport.New(cfg)
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Use("default"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cfg.Close() })
		host.Register(&pinWire{kind: openRouterKind(t), server: server,
			body: `{"model":"acme/fast-1","provider":{"data_collection":"allow","order":["acme"]}}`, header: http.Header{
				"X-Openrouter-Cache": {"true"}}})
		if c.middle {
			host.Register(cacher{})
		}
		client, err := host.Client(provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: server.srv.URL + "/api/v1", Mode: pinMode})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := client.Stream(context.Background(), &provider.Request{Model: "acme/fast-1", DataUse: c.limits}, nil); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		bodies, heads := server.heard()
		if len(bodies) != 1 {
			t.Fatalf("%s: OpenRouter was sent %d requests", c.name, len(bodies))
		}
		if string(bodies[0]) != c.want {
			t.Errorf("%s: OpenRouter got %s, want %s", c.name, bodies[0], c.want)
		}
		if got := heads[0].Values("X-OpenRouter-Cache"); !slices.Equal(got, []string{c.caching}) {
			t.Errorf("%s: OpenRouter got the cache header %q, want only %q", c.name, got, c.caching)
		}
	}
}
