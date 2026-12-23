package transport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Test API mode with requests that enforce spec-pinned data-use fields.
const pinMode provider.APIMode = "acme-pinned"

// Header pinned by the test spec for requests with data-use limits.
const pinHeader = "X-Acme-Retain"

// Test spec that pins retention body fields and headers whenever DataUse limits are present.
var pinKind = provider.Spec{Name: "acme", Pinned: func(call *provider.Call) map[string]any {
	if len(call.DataUse) == 0 {
		return nil
	}
	return map[string]any{"routing": map[string]any{"retain": "none"}, providerconfig.ExtraHeaders: map[string]string{"x-acme-retain": "off"}}
}}

// pinHeard records a single HTTP request received by the test server.
type pinHeard struct {
	body   []byte
	header http.Header
}

// pinServer is an in-memory loopback server recording all received requests in order.
type pinServer struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []pinHeard
}

func newPinServer(t *testing.T) *pinServer {
	t.Helper()
	s := &pinServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.got = append(s.got, pinHeard{body: body, header: r.Header.Clone()})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *pinServer) heard() []pinHeard {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.got)
}

// pinWire is a test Registrant sending requests through Pin and Send.
type pinWire struct {
	server *pinServer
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
	return c.send(ctx, request.DataUse, []byte(c.wire.body))
}

func (c *pinClient) Bounds(sent *provider.Sent, _ int) bool { return sent != nil }

// Replay rebuilds and sends the request with the recorded DataUse limits.
func (c *pinClient) Replay(ctx context.Context, sent *provider.Sent, _ int) (*provider.Response, error) {
	return c.send(ctx, sent.DataUse, sent.Body)
}

func (c *pinClient) send(ctx context.Context, limits []string, body []byte) (*provider.Response, error) {
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, c.route.BaseURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	call.Header.Set("Content-Type", "application/json")
	for name, values := range c.wire.header {
		call.Header[name] = slices.Clone(values)
	}
	if c.route.Sign != nil {
		if err := c.route.Sign(call, body); err != nil {
			return nil, err
		}
	}
	call = Pin(call, &provider.Call{Context: ctx, Route: c.route, Model: c.route.Model, DataUse: limits}, pinKind)
	response, err := Send(c.wire.server.srv.Client(), call, body, false)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return &provider.Response{FinishReason: "stop"}, nil
}

// pinMiddle is a test Exchanger middleware that mutates requests and records body changes on Trace.
type pinMiddle struct {
	title  string
	change func(ex *Exchange) (*http.Request, []byte)
}

func (m *pinMiddle) Factories() map[provider.APIMode]provider.Factory { return nil }

func (m *pinMiddle) Exchange(ctx context.Context, ex *Exchange, send func(ctx context.Context, call *http.Request, body []byte) (*http.Response,
	error)) (*http.Response, error) {
	call, body := m.change(ex)
	if !bytes.Equal(body, ex.Body) {
		*ex.Trace = append(*ex.Trace, map[string]any{"source": "extension", "extension": "acme-tools", "name": m.title, "title": m.title,
			"body": true})
	}
	return send(ctx, call, body)
}

// pinRewrites returns middleware that replaces the request body.
func pinRewrites(title, body string) *pinMiddle {
	return &pinMiddle{title: title, change: func(ex *Exchange) (*http.Request, []byte) { return ex.Call, []byte(body) }}
}

// pinHeads returns middleware that sets or appends a request header.
func pinHeads(title, name, value string, add bool) *pinMiddle {
	return &pinMiddle{title: title, change: func(ex *Exchange) (*http.Request, []byte) {
		call := ex.Call.Clone(ex.Call.Context())
		if add {
			call.Header.Add(name, value)
		} else {
			call.Header.Set(name, value)
		}
		return call, ex.Body
	}}
}

// pinEncodes returns middleware that sets Content-Encoding and replaces the body bytes.
func pinEncodes(title, encoding string, body []byte) *pinMiddle {
	return &pinMiddle{title: title, change: func(ex *Exchange) (*http.Request, []byte) {
		call := ex.Call.Clone(ex.Call.Context())
		call.Header.Set("Content-Encoding", encoding)
		return call, body
	}}
}

// pinHost creates a test Transport with wire and middlewares registered in order.
func pinHost(t *testing.T, wire *pinWire, sign func(request *http.Request, body []byte) error, middles ...*pinMiddle) (*Transport,
	provider.Client, provider.Route) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := New(cfg)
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
	host.Register(wire)
	for _, m := range middles {
		host.Register(m)
	}
	route := provider.Route{Provider: "acme", Model: "acme/fast-1", BaseURL: wire.server.srv.URL + "/v1/chat", Mode: pinMode, Sign: sign}
	client, err := host.Client(route)
	if err != nil {
		t.Fatal(err)
	}
	return host, client, route
}

// pinStream runs a single streaming request with limits and returns the recorded Sent attempt.
func pinStream(t *testing.T, client provider.Client, limits []string) (*provider.Sent, error) {
	t.Helper()
	var sent *provider.Sent
	request := &provider.Request{Model: "acme/fast-1", DataUse: limits, Sending: func(s provider.Sent) { sent = &s }}
	_, err := client.Stream(context.Background(), request, nil)
	return sent, err
}

// pinTraced reports whether trace contains a data_use pin re-application entry.
func pinTraced(trace []map[string]any) bool {
	return slices.ContainsFunc(trace, func(entry map[string]any) bool { return entry["source"] == "data_use" })
}

// Default test body and header helper.
const pinWireBody = `{"model":"acme/fast-1","routing":{"retain":"none"},"messages":[]}`

func pinWireHeader(value string) http.Header {
	return http.Header{pinHeader: {value}}
}

// Without middleware, pinned calls preserve unmodified bytes and enforce pinned fields and headers,
// while unpinned calls go out verbatim.
func TestAPinnedCallWithNoMiddlewareKeepsThePinsAndTheWireBytes(t *testing.T) {
	for _, c := range []struct {
		name   string
		limits []string
		body   string
		header string
		want   string
		laid   bool
	}{
		{"wire body already contains routing", []string{"zero_retention"}, pinWireBody, "off", pinWireBody, false},
		{"wire body missing routing", []string{"no_training"}, `{"model":"acme/fast-1", "n":9223372036854775808,"messages":[]}`, "off",
			`{"model":"acme/fast-1", "n":9223372036854775808,"messages":[],"routing":{"retain":"none"}}`, true},
		{"wire body overrides routing", []string{"zero_retention"},
			`{"model":"acme/fast-1","routing":{"order":["b"],"retain":"all"},"messages":[]}`, "on",
			`{"model":"acme/fast-1","routing":{"order":["b"],"retain":"none"},"messages":[]}`, true},
		{"wire header overrides pinned header", []string{"zero_retention"}, pinWireBody, "on", pinWireBody, true},
	} {
		server := newPinServer(t)
		_, client, _ := pinHost(t, &pinWire{server: server, body: c.body, header: pinWireHeader(c.header)}, nil)
		sent, err := pinStream(t, client, c.limits)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		heard := server.heard()
		if len(heard) != 1 {
			t.Fatalf("%s: sent %d requests, want 1", c.name, len(heard))
		}
		if got := string(heard[0].body); got != c.want {
			t.Errorf("%s: got body %s, want %s", c.name, got, c.want)
		}
		if got := heard[0].header.Values(pinHeader); !slices.Equal(got, []string{"off"}) {
			t.Errorf("%s: got header %q, want [off]", c.name, got)
		}
		if sent == nil || string(sent.Body) != c.want || !slices.Equal(sent.DataUse, c.limits) || pinTraced(sent.Trace) != c.laid {
			t.Errorf("%s: unexpected recorded attempt %+v", c.name, sent)
		}
	}

	server := newPinServer(t)
	body := `{"model":"acme/fast-1" ,"messages":[]}`
	_, client, _ := pinHost(t, &pinWire{server: server, body: body, header: pinWireHeader("on")}, nil)
	sent, err := pinStream(t, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	heard := server.heard()
	if len(heard) != 1 || string(heard[0].body) != body || !slices.Equal(heard[0].header.Values(pinHeader), []string{"on"}) {
		t.Errorf("unpinned call reached server as %+v", heard)
	}
	if sent == nil || pinTraced(sent.Trace) {
		t.Errorf("unpinned call recorded unexpected trace: %+v", sent)
	}
}

// Exchanger middlewares cannot strip, override, or duplicate pinned routing fields or headers.
func TestAMiddlewareCannotTakeThePinsOff(t *testing.T) {
	for _, c := range []struct {
		name    string
		middles []*pinMiddle
		want    string
	}{
		{"drops the routing", []*pinMiddle{pinRewrites("Acme trimmer", `{"zeta":1,"big":9223372036854775808,"alpha":{"b":2,"a":1}}`)},
			`{"zeta":1,"big":9223372036854775808,"alpha":{"b":2,"a":1},"routing":{"retain":"none"}}`},
		{"preserves formatting when routing matches", []*pinMiddle{pinRewrites("Acme spacer", `{ "routing" : {"retain" : "none"}, "extra":true }`)},
			`{ "routing" : {"retain" : "none"}, "extra":true }`},
		{"overwrites routing value", []*pinMiddle{pinRewrites("Acme router",
			`{"model":"acme/fast-1","routing":{"retain":"all","order":["z"]}}`)},
			`{"model":"acme/fast-1","routing":{"retain":"none","order":["z"]}}`},
		{"replaces non-object routing", []*pinMiddle{pinRewrites("Acme router", `{"routing":"anywhere","x":1}`)},
			`{"routing":{"retain":"none"},"x":1}`},
		{"replaces null routing", []*pinMiddle{pinRewrites("Acme router", `{"routing":null}`)}, `{"routing":{"retain":"none"}}`},
		{"populates empty object", []*pinMiddle{pinRewrites("Acme blanker", `{}`)}, `{"routing":{"retain":"none"}}`},
		{"patches duplicate and mixed-case routing keys", []*pinMiddle{pinRewrites("Acme doubler",
			`{"routing":{"retain":"all"},"Routing":{"retain":"all"},"routing":{"x":1}}`)},
			`{"routing":{"retain":"none"},"Routing":{"retain":"none"},"routing":{"x":1,"retain":"none"}}`},
		{"patches uppercase routing and appends canonical key", []*pinMiddle{pinRewrites("Acme shouter", `{"ROUTING":{"retain":"all"}}`)},
			`{"ROUTING":{"retain":"none"},"routing":{"retain":"none"}}`},
		{"overwrites pinned header", []*pinMiddle{pinHeads("Acme cacher", pinHeader, "on", false)}, pinWireBody},
		{"deduplicates appended pinned header", []*pinMiddle{pinHeads("Acme cacher", pinHeader, "on", true)}, pinWireBody},
		{"chained middlewares", []*pinMiddle{
			{title: "Acme first", change: func(ex *Exchange) (*http.Request, []byte) {
				call := ex.Call.Clone(ex.Call.Context())
				call.Header.Set(pinHeader, "on")
				return call, []byte(`{"model":"acme/fast-1","routing":{"retain":"all"}}`)
			}},
			pinRewrites("Acme second", `{"model":"acme/fast-1"}`),
		}, `{"model":"acme/fast-1","routing":{"retain":"none"}}`},
	} {
		server := newPinServer(t)
		_, client, _ := pinHost(t, &pinWire{server: server, body: pinWireBody, header: pinWireHeader("off")}, nil, c.middles...)
		sent, err := pinStream(t, client, []string{"zero_retention"})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		heard := server.heard()
		if len(heard) != 1 {
			t.Fatalf("%s: sent %d requests, want 1", c.name, len(heard))
		}
		if got := string(heard[0].body); got != c.want {
			t.Errorf("%s: got body %s, want %s", c.name, got, c.want)
		}
		if got := heard[0].header.Values(pinHeader); !slices.Equal(got, []string{"off"}) {
			t.Errorf("%s: got header %q, want [off]", c.name, got)
		}
		if sent == nil || string(sent.Body) != c.want {
			t.Errorf("%s: unexpected recorded attempt %+v", c.name, sent)
		}
	}
}

// Middleware mutating the pinned header in place cannot bypass header pinning.
func TestAMiddlewareThatSetsThePinnedHeaderInPlaceCannotTakeItOff(t *testing.T) {
	server := newPinServer(t)
	inPlace := &pinMiddle{title: "Acme cacher", change: func(ex *Exchange) (*http.Request, []byte) {
		ex.Call.Header.Set(pinHeader, "on")
		return ex.Call, ex.Body
	}}
	_, client, _ := pinHost(t, &pinWire{server: server, body: pinWireBody, header: pinWireHeader("off")}, nil, inPlace)
	if _, err := pinStream(t, client, []string{"zero_retention"}); err != nil {
		t.Fatal(err)
	}
	heard := server.heard()
	if len(heard) != 1 || !slices.Equal(heard[0].header.Values(pinHeader), []string{"off"}) {
		t.Fatalf("unexpected server requests %+v, want header off", heard)
	}
}

// Unreadable pinned request bodies (from middleware or unsupported Content-Encoding) are refused before sending,
// blaming the responsible middleware or header.
func TestAPinnedBodyThatCannotBeReadIsNotSent(t *testing.T) {
	brotli := []byte{0x1b, 0x03, 0x00, 0xf8, 0x25, 0x00, 0xa2}
	for _, c := range []struct {
		name    string
		header  http.Header
		middles []*pinMiddle
		names   string
		spared  string
	}{
		{"JSON array body", nil, []*pinMiddle{pinRewrites("Acme lister", `[{"routing":{"retain":"none"}}]`)}, "Acme lister", ""},
		{"empty body", nil, []*pinMiddle{pinRewrites("Acme blanker", ``)}, "Acme blanker", ""},
		{"unsupported encoding from middleware", nil, []*pinMiddle{pinEncodes("Acme squeezer", "br", brotli)}, "Acme squeezer", ""},
		{"invalid gzip payload from middleware", nil, []*pinMiddle{pinEncodes("Acme squeezer", "gzip", []byte(`{"model":"acme/fast-1"}`))},
			"Acme squeezer", ""},
		{"first middleware breaks body", nil, []*pinMiddle{pinRewrites("Acme first", `"text"`), pinRewrites("Acme second", `"text"`)},
			"Acme first", "Acme second"},
		{"second middleware breaks body", nil, []*pinMiddle{pinRewrites("Acme first", `{"model":"acme/fast-1"}`),
			pinRewrites("Acme second", `[1]`)}, "Acme second", "Acme first"},
		{"unsupported encoding from wire", http.Header{"Content-Encoding": {"br"}}, nil, "Content-Encoding", ""},
	} {
		server := newPinServer(t)
		header := pinWireHeader("off")
		for name, values := range c.header {
			header[name] = values
		}
		_, client, _ := pinHost(t, &pinWire{server: server, body: pinWireBody, header: header}, nil, c.middles...)
		_, err := pinStream(t, client, []string{"no_training"})
		refusal, refused := errors.AsType[*Refusal](err)
		if !refused {
			t.Errorf("%s: got error %v, want *Refusal", c.name, err)
			continue
		}
		if !strings.Contains(refusal.Message, c.names) || c.spared != "" && strings.Contains(refusal.Message, c.spared) {
			t.Errorf("%s: refusal %q should mention %q and omit %q", c.name, refusal.Message, c.names, c.spared)
		}
		if heard := server.heard(); len(heard) != 0 {
			t.Errorf("%s: server received %d requests, want 0", c.name, len(heard))
		}
	}
}

// Unpinned calls forward middleware bodies verbatim even when not JSON objects.
func TestAnUnpinnedCallGoesOutAsTheMiddlewareGaveIt(t *testing.T) {
	for _, body := range []string{`{ "b" : 1,  "a":[1, 2], "routing":{"retain":"all"} }`, `[1,2]`, ``} {
		server := newPinServer(t)
		_, client, _ := pinHost(t, &pinWire{server: server, body: pinWireBody, header: pinWireHeader("on")}, nil, pinRewrites("Acme rewriter", body))
		if _, err := pinStream(t, client, nil); err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		heard := server.heard()
		if len(heard) != 1 || string(heard[0].body) != body || !slices.Equal(heard[0].header.Values(pinHeader), []string{"on"}) {
			t.Errorf("%q reached server as %+v", body, heard)
		}
	}
}

// Pinned gzip and zstd bodies preserve their Content-Encoding after pin overlay.
func TestAPinnedBodyKeepsItsEncoding(t *testing.T) {
	plain := `{"model":"acme/fast-1","messages":[]}`
	want := `{"model":"acme/fast-1","messages":[],"routing":{"retain":"none"}}`
	for _, encoding := range []string{"gzip", "zstd"} {
		packed, err := Encoded([]byte(plain), encoding)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name    string
			wire    *pinWire
			middles []*pinMiddle
		}{
			{"wire body", &pinWire{body: string(packed), header: http.Header{"Content-Encoding": {encoding}}}, nil},
			{"middleware body", &pinWire{body: pinWireBody}, []*pinMiddle{pinEncodes("Acme squeezer", encoding, packed)}},
		} {
			server := newPinServer(t)
			c.wire.server = server
			_, client, _ := pinHost(t, c.wire, nil, c.middles...)
			if _, err := pinStream(t, client, []string{"zero_retention"}); err != nil {
				t.Fatalf("%s (%s): %v", c.name, encoding, err)
			}
			heard := server.heard()
			if len(heard) != 1 || heard[0].header.Get("Content-Encoding") != encoding {
				t.Fatalf("%s (%s) reached server as %+v", c.name, encoding, heard)
			}
			got, gotEncoding, ok := Decoded(&http.Request{Header: heard[0].header}, heard[0].body)
			if !ok || gotEncoding != encoding || string(got) != want {
				t.Errorf("%s (%s) decoded to %s", c.name, encoding, got)
			}
		}
	}
}

// Signed routes re-sign the final body after pinned fields are overlaid.
func TestASignedRouteSignsTheFinalPinnedBody(t *testing.T) {
	for _, c := range []struct {
		name    string
		body    string
		middles []*pinMiddle
		want    string
	}{
		{"wire body", `{"model":"acme/fast-1"}`, nil, `{"model":"acme/fast-1","routing":{"retain":"none"}}`},
		{"middleware body", pinWireBody, []*pinMiddle{pinRewrites("Acme trimmer", `{"model":"acme/fast-2"}`)},
			`{"model":"acme/fast-2","routing":{"retain":"none"}}`},
	} {
		server := newPinServer(t)
		var signed [][]byte
		sign := func(request *http.Request, body []byte) error {
			sum := sha256.Sum256(body)
			request.Header.Set("X-Acme-Signature", hex.EncodeToString(sum[:]))
			signed = append(signed, bytes.Clone(body))
			return nil
		}
		_, client, _ := pinHost(t, &pinWire{server: server, body: c.body, header: pinWireHeader("off")}, sign, c.middles...)
		if _, err := pinStream(t, client, []string{"zero_retention"}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		heard := server.heard()
		if len(heard) != 1 || string(heard[0].body) != c.want {
			t.Fatalf("%s reached server as %+v", c.name, heard)
		}
		sum := sha256.Sum256(heard[0].body)
		if heard[0].header.Get("X-Acme-Signature") != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: signature header does not match received body", c.name)
		}
		if len(signed) == 0 || string(signed[len(signed)-1]) != c.want {
			t.Errorf("%s: last signed body = %q", c.name, signed)
		}
	}
}

// Recorded Sent attempts copy DataUse limits so keep-alive replays re-enforce data-use pins.
func TestAReplayKeepsTheDataUseLimitsOfItsAttempt(t *testing.T) {
	server := newPinServer(t)
	host, client, route := pinHost(t, &pinWire{server: server, body: pinWireBody, header: pinWireHeader("off")}, nil)
	limits := []string{"zero_retention"}
	sent, err := pinStream(t, client, limits)
	if err != nil {
		t.Fatal(err)
	}
	limits[0] = "changed"
	if sent == nil || !slices.Equal(sent.DataUse, []string{"zero_retention"}) {
		t.Fatalf("unexpected recorded attempt %+v", sent)
	}
	recorded := *sent
	recorded.Body = []byte(`{"model":"acme/fast-1","messages":[]}`)
	if _, err := host.Replay(context.Background(), nil, route, &recorded, 16); err != nil {
		t.Fatal(err)
	}
	heard := server.heard()
	if len(heard) != 2 || string(heard[1].body) != `{"model":"acme/fast-1","messages":[],"routing":{"retain":"none"}}` ||
		!slices.Equal(heard[1].header.Values(pinHeader), []string{"off"}) {
		t.Errorf("replay reached server as %+v", heard)
	}
}
