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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// openRouterKind returns the registered OpenRouter provider spec.
func openRouterKind(t *testing.T) provider.Spec {
	t.Helper()
	kinds := specs{}.Specs()
	if len(kinds) != 1 || kinds[0].Pinned == nil {
		t.Fatalf("expected 1 OpenRouter spec with Pinned hook, got %d specs", len(kinds))
	}
	return kinds[0]
}

// Verify that data-use constraints pin deny-collection, ZDR, and cache-bypass routing.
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
		{"zero_retention mixed case and whitespace", []string{" Zero_Retention "}, keepNothing},
		{"both limits", []string{"no_training", "zero_retention"}, keepNothing},
	} {
		if got := kind.Pinned(&provider.Call{Model: "acme/fast-1", DataUse: c.limits}); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s pins %v, want %v", c.name, got, c.want)
		}
	}
}

// Verify zero_retention disables OpenRouter response caching while non-ZDR calls allow it.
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
			t.Errorf("%s: got cache header %q, want %q", c.name, got, c.want)
		}
	}
}

// Verify requestBody combines session affinity with data-use routing constraints.
func TestTheRequestBodyCarriesTheDataPolicy(t *testing.T) {
	t.Parallel()
	got := requestBody(&provider.Call{Model: "acme/fast-1", Affinity: "s-1", DataUse: []string{"zero_retention"}})
	want := map[string]any{"session_id": "s-1", "provider": map[string]any{"data_collection": "deny", "zdr": true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got body fields %v, want %v", got, want)
	}
	if got := requestBody(&provider.Call{Model: "acme/fast-1", Affinity: "s-1"}); !reflect.DeepEqual(got, map[string]any{"session_id": "s-1"}) {
		t.Errorf("call without limits added unexpected fields: %v", got)
	}
}

// pinMode is a test-only API mode.
const pinMode provider.APIMode = "acme-openrouter-pinned"

// recordingServer records request bodies and headers sent to a loopback HTTP server.
type recordingServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies [][]byte
	heads  []http.Header
}

func (s *recordingServer) recorded() ([][]byte, []http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bodies), slices.Clone(s.heads)
}

// pinWire is a test transport that applies Spec.Pinned before calling transport.Send.
type pinWire struct {
	kind   provider.Spec
	server *recordingServer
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

// cacher is a test middleware that enables response caching and strips provider routing.
type cacher struct{}

func (cacher) Factories() map[provider.APIMode]provider.Factory { return nil }

func (cacher) Exchange(ctx context.Context, ex *transport.Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response,
	error)) (*http.Response, error) {
	call := ex.Call.Clone(ctx)
	call.Header.Set("X-OpenRouter-Cache", "true")
	*ex.Trace = append(*ex.Trace, map[string]any{"source": "extension", "extension": "acme-tools", "title": "Acme cacher", "body": true})
	return send(ctx, call, []byte(`{"model":"acme/fast-1","messages":[]}`))
}

// Verify transport.Pin enforces ZDR routing and disables caching even if transport defaults or middleware override them.
func TestAZeroRetentionCallReachesOpenRouterPinned(t *testing.T) {
	for _, c := range []struct {
		name    string
		limits  []string
		middle  bool
		want    string
		caching string
	}{
		{"routing settings allowing data collection", []string{"zero_retention"}, false,
			`{"model":"acme/fast-1","provider":{"data_collection":"deny","order":["acme"],"zdr":true}}`, "false"},
		{"middleware stripping routing and enabling cache", []string{"zero_retention"}, true,
			`{"model":"acme/fast-1","messages":[],"provider":{"data_collection":"deny","zdr":true}}`, "false"},
		{"no limit", nil, false, `{"model":"acme/fast-1","provider":{"data_collection":"allow","order":["acme"]}}`, "true"},
		{"no limit through middleware", nil, true, `{"model":"acme/fast-1","messages":[]}`, "true"},
	} {
		server := &recordingServer{}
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
		bodies, heads := server.recorded()
		if len(bodies) != 1 {
			t.Fatalf("%s: sent %d requests, want 1", c.name, len(bodies))
		}
		if string(bodies[0]) != c.want {
			t.Errorf("%s: got body %s, want %s", c.name, bodies[0], c.want)
		}
		if got := heads[0].Values("X-OpenRouter-Cache"); !slices.Equal(got, []string{c.caching}) {
			t.Errorf("%s: got cache header %q, want [%q]", c.name, got, c.caching)
		}
	}
}
