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

	"github.com/lotekrelay/icebath/v2/internal/mcp"
)

// sseRequest records an incoming HTTP request and the response classification sent by a test origin.
type sseRequest struct {
	origin, method, path, query string
	header                      http.Header
	answer                      string
}

// sseOrigins is a two-origin loopback SSE-only MCP server supporting optional cross-origin stream redirects.
type sseOrigins struct {
	home, away *httptest.Server
	redirect   bool
	answers    chan string
	quit       chan struct{}
	mu         sync.Mutex
	heard      []sseRequest
}

// newSSEOrigins starts the home and away test origins and registers cleanup handlers.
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
	// Close open SSE streams before shutting down httptest servers.
	t.Cleanup(func() { close(o.quit) })
	return o
}

// note records a request and its response classification.
func (o *sseOrigins) note(origin string, r *http.Request, answer string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.heard = append(o.heard, sseRequest{origin: origin, method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone(),
		answer: answer})
}

// find returns the first recorded request matching origin, method, and answer.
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

// stream serves SSE messages until the client disconnects or the test ends.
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

// answer handles posted JSON-RPC messages and queues responses onto the SSE stream.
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

// echoed reports whether probe discovered only the echo tool.
func echoed(probe Probe) bool {
	return len(probe.Tools) == 1 && probe.Tools[0].Name == "echo"
}

// TestSSERedirectKeepsTheCredentialBoundary verifies that cross-origin SSE redirects strip Authorization, Referer, and query secrets, and strip custom headers when strict_redirect_headers is set.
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
				t.Errorf("probe tools = %+v, want echo", probe.Tools)
			}
			for _, at := range []struct{ method, answer string }{{http.MethodGet, "redirect"}, {http.MethodPost, "message"}} {
				got, ok := o.find("home", at.method, at.answer)
				if !ok {
					t.Fatalf("home origin missed %s (%s)", at.method, at.answer)
				}
				if got.header.Get("X-Tenant") != "tenant-a" || got.header.Get("Authorization") != "Bearer token-a" {
					t.Errorf("home %s %s headers = %v", at.method, got.path, got.header)
				}
			}
			if first, _ := o.find("home", http.MethodGet, "redirect"); first.query != "key=query-secret-a" {
				t.Errorf("home stream query = %q", first.query)
			}
			away, ok := o.find("away", http.MethodGet, "stream")
			if !ok {
				t.Fatal("stream never reached away origin")
			}
			for _, header := range []string{"Authorization", "Referer"} {
				if value := away.header.Get(header); value != "" {
					t.Errorf("away origin leaked %s = %q", header, value)
				}
			}
			if strings.Contains(away.query, "query-secret-a") {
				t.Errorf("away origin leaked query key in %q", away.query)
			}
			want := map[bool]string{true: "", false: "tenant-a"}[strict]
			if got := away.header.Get("X-Tenant"); got != want {
				t.Errorf("away origin X-Tenant = %q, want %q", got, want)
			}
		})
	}
}

// TestStrictServerFallsBackToSSE verifies that strict-redirect servers fall back from Streamable HTTP to SSE while keeping custom headers on the home origin.
func TestStrictServerFallsBackToSSE(t *testing.T) {
	m, cfg, _ := managed(t, "")
	o := newSSEOrigins(t, false)
	raw := map[string]any{"url": o.home.URL + "/mcp", "strict_redirect_headers": true, "headers": map[string]any{"X-Tenant": "tenant-a"}}
	probe, err := m.Probe(context.Background(), cfg, "remote", raw, 10*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !echoed(probe) {
		t.Errorf("probe tools = %+v, want echo", probe.Tools)
	}
	if _, ok := o.find("home", http.MethodPost, "refused"); !ok {
		t.Error("Streamable HTTP was not attempted")
	}
	stream, ok := o.find("home", http.MethodGet, "stream")
	if !ok {
		t.Fatal("SSE fallback was not attempted after Streamable HTTP rejection")
	}
	if got := stream.header.Get("X-Tenant"); got != "tenant-a" {
		t.Errorf("SSE stream X-Tenant = %q, want tenant-a", got)
	}
}
