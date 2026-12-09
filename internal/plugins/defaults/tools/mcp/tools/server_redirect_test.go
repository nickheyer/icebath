package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/mcp"
)

// sseRequest is one request that a test origin got, and the way the origin answered it: stream, message, redirect, refused or missing
type sseRequest struct {
	origin, method, path, query string
	header                      http.Header
	answer                      string
}

// sseOrigins is a loopback MCP server that only speaks SSE, on two origins with two ports. The home origin takes the posted messages and
// refuses Streamable HTTP, a HEAD and a plain GET with 405. An event stream request for /mcp gets the stream from home, or with redirect
// set, a 302 to /stream on the away origin with the same query, and the away origin then serves the stream. Every answer to a message
// goes out on the open event stream
type sseOrigins struct {
	home, away *httptest.Server
	redirect   bool
	answers    chan string
	quit       chan struct{}
	mu         sync.Mutex
	heard      []sseRequest
}

// newSSEOrigins starts the two origins and stops them when the test ends
func newSSEOrigins(t *testing.T, redirect bool) *sseOrigins {
	t.Helper()
	o := &sseOrigins{redirect: redirect, answers: make(chan string, 16), quit: make(chan struct{})}
	o.away = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/stream" {
			o.note("away", r, "stream")
			o.stream(w, r)
			return
		}
		o.note("away", r, "missing")
		http.NotFound(w, r)
	}))
	o.home = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/messages":
			o.note("home", r, "message")
			o.answer(w, r)
		case r.URL.Path != "/mcp":
			o.note("home", r, "missing")
			http.NotFound(w, r)
		case r.Method != http.MethodGet || !strings.Contains(r.Header.Get("Accept"), "text/event-stream"):
			o.note("home", r, "refused")
			w.WriteHeader(http.StatusMethodNotAllowed)
		case o.redirect:
			o.note("home", r, "redirect")
			http.Redirect(w, r, o.away.URL+"/stream?"+r.URL.RawQuery, http.StatusFound)
		default:
			o.note("home", r, "stream")
			o.stream(w, r)
		}
	}))
	t.Cleanup(o.away.Close)
	t.Cleanup(o.home.Close)
	// The open streams end before the servers close, because a server waits for its open requests
	t.Cleanup(func() { close(o.quit) })
	return o
}

// note records one request and the answer that the origin gives it
func (o *sseOrigins) note(origin string, r *http.Request, answer string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.heard = append(o.heard, sseRequest{origin: origin, method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(),
		answer: answer})
}

// find returns the first request that the origin answered with the answer for the method, and false when no such request came
func (o *sseOrigins) find(origin, method, answer string) (sseRequest, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, r := range o.heard {
		if r.origin == origin && r.method == method && r.answer == answer {
			return r, true
		}
	}
	return sseRequest{}, false
}

// stream serves the event stream: the message address first, then each answer, until the client leaves or the test ends
func (o *sseOrigins) stream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "event: endpoint\ndata: /messages\n\n")
	w.(http.Flusher).Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-o.quit:
			return
		case answer := <-o.answers:
			io.WriteString(w, "event: message\ndata: "+answer+"\n\n")
			w.(http.Flusher).Flush()
		}
	}
}

// answer accepts one posted message and puts the answer to a request on the event stream: the handshake, a list with the echo tool,
// and an empty result for any other request
func (o *sseOrigins) answer(w http.ResponseWriter, r *http.Request) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusAccepted)
	if len(msg.ID) == 0 || string(msg.ID) == "null" {
		return
	}
	result := `{}`
	switch msg.Method {
	case mcp.MethodInitialize:
		result = `{"protocolVersion":"` + mcp.HandshakeVersion + `","capabilities":{"tools":{}},` +
			`"serverInfo":{"name":"sse-test","version":"1.0.0"}}`
	case mcp.MethodToolsList:
		result = `{"tools":[{"name":"echo","description":"Echoes the text.","inputSchema":{"type":"object"}}]}`
	}
	o.answers <- `{"jsonrpc":"2.0","id":` + string(msg.ID) + `,"result":` + result + `}`
}

// echoed reports whether a probe found exactly the echo tool
func echoed(probe Probe) bool {
	return len(probe.Tools) == 1 && probe.Tools[0].Name == "echo"
}

// TestSSERedirectKeepsTheCredentialBoundary checks a server reached over SSE when its event stream redirects to another port. The home
// origin gets the configured headers and the query key on the stream request and on every message. The request to the other origin has
// no Authorization, no Referer and no query key, and it has the plain configured header only when the server has no strict redirects
func TestSSERedirectKeepsTheCredentialBoundary(t *testing.T) {
	for name, strict := range map[string]bool{"strict": true, "plain": false} {
		t.Run(name, func(t *testing.T) {
			m, cfg, _ := managed(t, "")
			o := newSSEOrigins(t, true)
			raw := map[string]any{"url": o.home.URL + "/mcp?key=query-secret-a", "transport": "sse", "strict_redirect_headers": strict,
				"headers": map[string]any{"X-Tenant": "tenant-a", "Authorization": "Bearer token-a"}}
			probe, err := m.Probe(context.Background(), cfg, "remote", raw, 10*time.Second, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !echoed(probe) {
				t.Errorf("the probe found %+v, want the echo tool", probe.Tools)
			}
			for _, at := range []struct{ method, answer string }{{http.MethodGet, "redirect"}, {http.MethodPost, "message"}} {
				got, ok := o.find("home", at.method, at.answer)
				if !ok {
					t.Fatalf("the home origin never got a %s that it answered with %s", at.method, at.answer)
				}
				if got.header.Get("X-Tenant") != "tenant-a" || got.header.Get("Authorization") != "Bearer token-a" {
					t.Errorf("the home origin got the %s %s with %v, want the configured headers", at.method, got.path, got.header)
				}
			}
			if first, _ := o.find("home", http.MethodGet, "redirect"); first.query != "key=query-secret-a" {
				t.Errorf("the home origin got the stream request with the query %q", first.query)
			}
			away, ok := o.find("away", http.MethodGet, "stream")
			if !ok {
				t.Fatal("the stream never reached the other origin")
			}
			for _, header := range []string{"Authorization", "Referer"} {
				if value := away.header.Get(header); value != "" {
					t.Errorf("the other origin got %s = %q", header, value)
				}
			}
			if strings.Contains(away.query, "query-secret-a") {
				t.Errorf("the other origin got the query key in %q", away.query)
			}
			want := map[bool]string{true: "", false: "tenant-a"}[strict]
			if got := away.header.Get("X-Tenant"); got != want {
				t.Errorf("the other origin got X-Tenant = %q, want %q", got, want)
			}
		})
	}
}

// TestStrictServerFallsBackToSSE checks that a server with strict redirects that refuses Streamable HTTP on its first connect is
// reached over SSE, like any other server, and keeps its configured header on its own origin
func TestStrictServerFallsBackToSSE(t *testing.T) {
	m, cfg, _ := managed(t, "")
	o := newSSEOrigins(t, false)
	raw := map[string]any{"url": o.home.URL + "/mcp", "strict_redirect_headers": true, "headers": map[string]any{"X-Tenant": "tenant-a"}}
	probe, err := m.Probe(context.Background(), cfg, "remote", raw, 10*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !echoed(probe) {
		t.Errorf("the probe found %+v, want the echo tool", probe.Tools)
	}
	if _, ok := o.find("home", http.MethodPost, "refused"); !ok {
		t.Error("the server was never tried over Streamable HTTP")
	}
	stream, ok := o.find("home", http.MethodGet, "stream")
	if !ok {
		t.Fatal("the server was never tried over SSE after Streamable HTTP failed")
	}
	if got := stream.header.Get("X-Tenant"); got != "tenant-a" {
		t.Errorf("the SSE stream request carried X-Tenant = %q, want tenant-a", got)
	}
}
