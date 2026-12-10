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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// API of the test's own wire, whose requests carry what their kind pins
const pinMode provider.APIMode = "acme-pinned"

// Header the test's own kind pins for a call with data use limits
const pinHeader = "X-Acme-Retain"

// Kind of the test's own: a call with any data use limit keeps its routing in the body and the header that keeps its answer out of a cache
var pinKind = provider.Spec{Name: "acme", Pinned: func(call *provider.Call) map[string]any {
	if len(call.DataUse) == 0 {
		return nil
	}
	return map[string]any{"routing": map[string]any{"retain": "none"}, providerconfig.ExtraHeaders: map[string]string{"x-acme-retain": "off"}}
}}

// One request the provider of the test was sent
type pinHeard struct {
	body   []byte
	header http.Header
}

// Provider of the test's own on loopback: every request it was sent, in order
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

// Wire of the test's own: each request goes out with the wire's own body and headers, signed when the route signs, pinned by the test's
// kind and handed to Send, as every wire of the tree does it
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

// A replay rebuilds its call with the data use limits of the attempt, as the wires of the tree do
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

// Request middleware of the test's own standing on the wire: change gives the request and body it sends in place of those it was handed,
// and a changed body is noted on the trace as the extensions' middlewares note it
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

// A middleware that sends the body in place of the request's own
func pinRewrites(title, body string) *pinMiddle {
	return &pinMiddle{title: title, change: func(ex *Exchange) (*http.Request, []byte) { return ex.Call, []byte(body) }}
}

// A middleware that sends a copy of the request with the header set, or added beside the value it holds, and the body as it was handed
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

// A middleware that sends a copy of the request whose body is in the encoding the header names
func pinEncodes(title, encoding string, body []byte) *pinMiddle {
	return &pinMiddle{title: title, change: func(ex *Exchange) (*http.Request, []byte) {
		call := ex.Call.Clone(ex.Call.Context())
		call.Header.Set("Content-Encoding", encoding)
		return call, body
	}}
}

// Host of the test's own with the wire and the middlewares registered, the first registered outermost, and a client of its route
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

// Streams one request with the limits, and the attempt the client recorded as it went out
func pinStream(t *testing.T, client provider.Client, limits []string) (*provider.Sent, error) {
	t.Helper()
	var sent *provider.Sent
	request := &provider.Request{Model: "acme/fast-1", DataUse: limits, Sending: func(s provider.Sent) { sent = &s }}
	_, err := client.Stream(context.Background(), request, nil)
	return sent, err
}

// Whether the trace notes that the pins were laid over the request again
func pinTraced(trace []map[string]any) bool {
	return slices.ContainsFunc(trace, func(entry map[string]any) bool { return entry["source"] == "data_use" })
}

// The body of a wire whose kind put the routing in it, and the header beside it
const pinWireBody = `{"model":"acme/fast-1","routing":{"retain":"none"},"messages":[]}`

func pinWireHeader(value string) http.Header {
	return http.Header{pinHeader: {value}}
}

// With no registrant on the wire a pinned call goes out holding the routing and the header its limits ask, every other byte of the wire's
// body as the wire wrote it, and the attempt recorded with that final body, the limits and a trace entry when the pins had to be laid
// again; a call with no limits goes out exactly as the wire built it
func TestAPinnedCallWithNoMiddlewareKeepsThePinsAndTheWireBytes(t *testing.T) {
	for _, c := range []struct {
		name   string
		limits []string
		body   string
		header string
		want   string
		laid   bool
	}{
		{"the wire's body holds the routing", []string{"zero_retention"}, pinWireBody, "off", pinWireBody, false},
		{"the wire's body lacks the routing", []string{"no_training"}, `{"model":"acme/fast-1", "n":9223372036854775808,"messages":[]}`, "off",
			`{"model":"acme/fast-1", "n":9223372036854775808,"messages":[],"routing":{"retain":"none"}}`, true},
		{"a setting laid other routing over it", []string{"zero_retention"},
			`{"model":"acme/fast-1","routing":{"order":["b"],"retain":"all"},"messages":[]}`, "on",
			`{"model":"acme/fast-1","routing":{"order":["b"],"retain":"none"},"messages":[]}`, true},
		{"the wire's header says another value", []string{"zero_retention"}, pinWireBody, "on", pinWireBody, true},
	} {
		server := newPinServer(t)
		_, client, _ := pinHost(t, &pinWire{server: server, body: c.body, header: pinWireHeader(c.header)}, nil)
		sent, err := pinStream(t, client, c.limits)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		heard := server.heard()
		if len(heard) != 1 {
			t.Fatalf("%s: the provider was sent %d requests", c.name, len(heard))
		}
		if got := string(heard[0].body); got != c.want {
			t.Errorf("%s: the provider got %s, want %s", c.name, got, c.want)
		}
		if got := heard[0].header.Values(pinHeader); !slices.Equal(got, []string{"off"}) {
			t.Errorf("%s: the provider got the header %q, want only off", c.name, got)
		}
		if sent == nil || string(sent.Body) != c.want || !slices.Equal(sent.DataUse, c.limits) || pinTraced(sent.Trace) != c.laid {
			t.Errorf("%s: the attempt was recorded as %+v", c.name, sent)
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
		t.Errorf("a call with no limits reached the provider as %+v", heard)
	}
	if sent == nil || pinTraced(sent.Trace) {
		t.Errorf("a call with no limits was recorded as %+v", sent)
	}
}

// Whatever a middleware or two in a row do to a pinned call, the provider gets the routing and the header its limits ask: a body that drops
// the routing gets it after its last member with every other byte as the middleware gave it, one that sets it to another value or no object
// gets it in place, one that names it twice or in other letter case gets it under each, one that still holds it goes out byte for byte,
// and a header set to another value or given a second one goes out as pinned
func TestAMiddlewareCannotTakeThePinsOff(t *testing.T) {
	for _, c := range []struct {
		name    string
		middles []*pinMiddle
		want    string
	}{
		{"drops the routing", []*pinMiddle{pinRewrites("Acme trimmer", `{"zeta":1,"big":9223372036854775808,"alpha":{"b":2,"a":1}}`)},
			`{"zeta":1,"big":9223372036854775808,"alpha":{"b":2,"a":1},"routing":{"retain":"none"}}`},
		{"keeps the routing in its own spacing", []*pinMiddle{pinRewrites("Acme spacer", `{ "routing" : {"retain" : "none"}, "extra":true }`)},
			`{ "routing" : {"retain" : "none"}, "extra":true }`},
		{"sets the routing to another value", []*pinMiddle{pinRewrites("Acme router",
			`{"model":"acme/fast-1","routing":{"retain":"all","order":["z"]}}`)},
			`{"model":"acme/fast-1","routing":{"retain":"none","order":["z"]}}`},
		{"sets the routing to no object", []*pinMiddle{pinRewrites("Acme router", `{"routing":"anywhere","x":1}`)},
			`{"routing":{"retain":"none"},"x":1}`},
		{"sets the routing to null", []*pinMiddle{pinRewrites("Acme router", `{"routing":null}`)}, `{"routing":{"retain":"none"}}`},
		{"sends an empty object", []*pinMiddle{pinRewrites("Acme blanker", `{}`)}, `{"routing":{"retain":"none"}}`},
		{"names the routing twice and in other case", []*pinMiddle{pinRewrites("Acme doubler",
			`{"routing":{"retain":"all"},"Routing":{"retain":"all"},"routing":{"x":1}}`)},
			`{"routing":{"retain":"none"},"Routing":{"retain":"none"},"routing":{"x":1,"retain":"none"}}`},
		{"names the routing only in capitals", []*pinMiddle{pinRewrites("Acme shouter", `{"ROUTING":{"retain":"all"}}`)},
			`{"ROUTING":{"retain":"none"},"routing":{"retain":"none"}}`},
		{"sets the pinned header to another value", []*pinMiddle{pinHeads("Acme cacher", pinHeader, "on", false)}, pinWireBody},
		{"adds a second value of the pinned header", []*pinMiddle{pinHeads("Acme cacher", pinHeader, "on", true)}, pinWireBody},
		{"two in a row", []*pinMiddle{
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
			t.Fatalf("%s: the provider was sent %d requests", c.name, len(heard))
		}
		if got := string(heard[0].body); got != c.want {
			t.Errorf("%s: the provider got %s, want %s", c.name, got, c.want)
		}
		if got := heard[0].header.Values(pinHeader); !slices.Equal(got, []string{"off"}) {
			t.Errorf("%s: the provider got the header %q, want only off", c.name, got)
		}
		if sent == nil || string(sent.Body) != c.want {
			t.Errorf("%s: the attempt was recorded as %+v", c.name, sent)
		}
	}
}

// A middleware that sets the pinned header on the very request it was handed and sends it on with the body it was handed still can't
// take the header off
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
		t.Fatalf("the provider got %+v, want the header off", heard)
	}
}

// A pinned call whose body a middleware made into one the pins can't be laid over is not sent: the refusal names the middleware that
// changed the body last, and the provider is sent nothing. A wire whose own body is in an encoding icebath can't read is refused the same
// way, naming the header to take off
func TestAPinnedBodyThatCannotBeReadIsNotSent(t *testing.T) {
	brotli := []byte{0x1b, 0x03, 0x00, 0xf8, 0x25, 0x00, 0xa2}
	for _, c := range []struct {
		name    string
		header  http.Header
		middles []*pinMiddle
		names   string
		spared  string
	}{
		{"a JSON array", nil, []*pinMiddle{pinRewrites("Acme lister", `[{"routing":{"retain":"none"}}]`)}, "Acme lister", ""},
		{"an empty body", nil, []*pinMiddle{pinRewrites("Acme blanker", ``)}, "Acme blanker", ""},
		{"a body in an encoding icebath can't read", nil, []*pinMiddle{pinEncodes("Acme squeezer", "br", brotli)}, "Acme squeezer", ""},
		{"a plain body under a gzip header", nil, []*pinMiddle{pinEncodes("Acme squeezer", "gzip", []byte(`{"model":"acme/fast-1"}`))},
			"Acme squeezer", ""},
		{"the first of two breaks it", nil, []*pinMiddle{pinRewrites("Acme first", `"text"`), pinRewrites("Acme second", `"text"`)},
			"Acme first", "Acme second"},
		{"the second of two breaks it", nil, []*pinMiddle{pinRewrites("Acme first", `{"model":"acme/fast-1"}`),
			pinRewrites("Acme second", `[1]`)}, "Acme second", "Acme first"},
		{"the wire's own body in an unknown encoding", http.Header{"Content-Encoding": {"br"}}, nil, "Content-Encoding", ""},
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
			t.Errorf("%s: the call gives %v, want a refusal", c.name, err)
			continue
		}
		if !strings.Contains(refusal.Message, c.names) || c.spared != "" && strings.Contains(refusal.Message, c.spared) {
			t.Errorf("%s: the refusal says %q, want it to name %q and not %q", c.name, refusal.Message, c.names, c.spared)
		}
		if heard := server.heard(); len(heard) != 0 {
			t.Errorf("%s: the provider was sent %d requests", c.name, len(heard))
		}
	}
}

// A call with no limits pins nothing: the body a middleware gives goes out byte for byte, whether or not it could be read
func TestAnUnpinnedCallGoesOutAsTheMiddlewareGaveIt(t *testing.T) {
	for _, body := range []string{`{ "b" : 1,  "a":[1, 2], "routing":{"retain":"all"} }`, `[1,2]`, ``} {
		server := newPinServer(t)
		_, client, _ := pinHost(t, &pinWire{server: server, body: pinWireBody, header: pinWireHeader("on")}, nil, pinRewrites("Acme rewriter", body))
		if _, err := pinStream(t, client, nil); err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		heard := server.heard()
		if len(heard) != 1 || string(heard[0].body) != body || !slices.Equal(heard[0].header.Values(pinHeader), []string{"on"}) {
			t.Errorf("%q reached the provider as %+v", body, heard)
		}
	}
}

// A pinned body in gzip or zstd, the wire's own or one a middleware gave, goes out in that encoding with the routing laid over it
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
			{"the wire's own body", &pinWire{body: string(packed), header: http.Header{"Content-Encoding": {encoding}}}, nil},
			{"a middleware's body", &pinWire{body: pinWireBody}, []*pinMiddle{pinEncodes("Acme squeezer", encoding, packed)}},
		} {
			server := newPinServer(t)
			c.wire.server = server
			_, client, _ := pinHost(t, c.wire, nil, c.middles...)
			if _, err := pinStream(t, client, []string{"zero_retention"}); err != nil {
				t.Fatalf("%s in %s: %v", c.name, encoding, err)
			}
			heard := server.heard()
			if len(heard) != 1 || heard[0].header.Get("Content-Encoding") != encoding {
				t.Fatalf("%s in %s reached the provider as %+v", c.name, encoding, heard)
			}
			got, gotEncoding, ok := Decoded(&http.Request{Header: heard[0].header}, heard[0].body)
			if !ok || gotEncoding != encoding || string(got) != want {
				t.Errorf("%s in %s reached the provider as %s", c.name, encoding, got)
			}
		}
	}
}

// A route that signs its requests signs the body that finally goes out, the pins laid over it, whether the pins were laid over the wire's
// own body or over one a middleware gave
func TestASignedRouteSignsTheFinalPinnedBody(t *testing.T) {
	for _, c := range []struct {
		name    string
		body    string
		middles []*pinMiddle
		want    string
	}{
		{"the wire's own body", `{"model":"acme/fast-1"}`, nil, `{"model":"acme/fast-1","routing":{"retain":"none"}}`},
		{"a middleware's body", pinWireBody, []*pinMiddle{pinRewrites("Acme trimmer", `{"model":"acme/fast-2"}`)},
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
			t.Fatalf("%s reached the provider as %+v", c.name, heard)
		}
		sum := sha256.Sum256(heard[0].body)
		if heard[0].header.Get("X-Acme-Signature") != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: the signature the provider got is not of the body it got", c.name)
		}
		if len(signed) == 0 || string(signed[len(signed)-1]) != c.want {
			t.Errorf("%s: the route signed %q last", c.name, signed)
		}
	}
}

// The attempt a pinned call recorded keeps the call's data use limits, as its own copy, so a keep-alive replaying it rebuilds the call
// with them and its replay goes out pinned even where the recorded body lacks the routing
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
		t.Fatalf("the attempt was recorded as %+v", sent)
	}
	recorded := *sent
	recorded.Body = []byte(`{"model":"acme/fast-1","messages":[]}`)
	if _, err := host.Replay(context.Background(), nil, route, &recorded, 16); err != nil {
		t.Fatal(err)
	}
	heard := server.heard()
	if len(heard) != 2 || string(heard[1].body) != `{"model":"acme/fast-1","messages":[],"routing":{"retain":"none"}}` ||
		!slices.Equal(heard[1].header.Values(pinHeader), []string{"off"}) {
		t.Errorf("the replay reached the provider as %+v", heard)
	}
}
