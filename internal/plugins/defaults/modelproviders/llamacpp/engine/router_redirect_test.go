package engine

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// speedMetric is included in redirect bodies to verify that metric() does not parse redirect responses.
const speedMetric = "llamacpp:predicted_tokens_seconds"

// hop records a request path and headers received by a bench test server.
type hop struct {
	path   string
	header http.Header
}

// bench is an httptest server that records incoming requests before running its handler.
type bench struct {
	server *httptest.Server
	mu     sync.Mutex
	hops   []hop
}

// newBench starts a loopback test server using answer as its handler.
func newBench(t *testing.T, answer http.HandlerFunc) *bench {
	t.Helper()
	b := &bench{}
	b.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.hops = append(b.hops, hop{path: r.URL.Path, header: r.Header.Clone()})
		b.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(b.server.Close)
	return b
}

// taken returns recorded requests.
func (b *bench) taken() []hop {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]hop(nil), b.hops...)
}

// record returns a server Record pointing at b's listening port.
func (b *bench) record() Record {
	return Record{Port: b.server.Listener.Addr().(*net.TCPAddr).Port}
}

// benchEngine creates an Engine in a temporary config directory along with its generated server key.
func benchEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	e := New(config.New(t.TempDir()), nil, nil, nil, nil)
	key, err := e.key()
	if err != nil {
		t.Fatal(err)
	}
	return e, key
}

// serverAnswer mocks standard llama.cpp endpoints with model-a loaded.
func serverAnswer(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/models":
		io.WriteString(w, `{"data":[{"id":"model-a","status":{"value":"loaded","args":["--ctx-size","4096"]}}]}`)
	case "/models/sse":
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"model":"model-a","data":{"status":"loading","progress":{"stages":["text_model"],"current":"text_model","value":0.5}}}`+
			"\n\n")
	case "/metrics":
		io.WriteString(w, speedMetric+`{model="model-a"} 12.5`+"\n")
	case "/props":
		io.WriteString(w, `{"default_generation_settings":{"n_ctx":4096}}`)
	}
}

// TestServerRequestsCarryTheKey verifies that model list, SSE, and metric requests include the server API key.
func TestServerRequestsCarryTheKey(t *testing.T) {
	e, key := benchEngine(t)
	home := newBench(t, serverAnswer)
	ctx := context.Background()
	listed, err := e.Listed(ctx, home.record())
	if err != nil || len(listed) != 1 || listed[0].ID != "model-a" || listed[0].Status != "loaded" {
		t.Fatalf("Listed() = %+v, err = %v", listed, err)
	}
	var told []Progress
	e.follow(ctx, home.record(), "model-a", func(p Progress) { told = append(told, p) })
	if len(told) != 1 || told[0] != (Progress{Stage: "text_model", Percent: 50}) {
		t.Errorf("SSE progress = %+v", told)
	}
	if speed := e.metric(ctx, home.record(), "model-a", speedMetric); speed != 12.5 {
		t.Errorf("metric() = %v, want 12.5", speed)
	}
	hops := home.taken()
	if len(hops) != 3 {
		t.Fatalf("recorded requests = %+v, want 3", hops)
	}
	for _, h := range hops {
		if got := h.header.Get("Authorization"); got != "Bearer "+key {
			t.Errorf("%s got Authorization = %q", h.path, got)
		}
	}
	if got := hops[1].header.Get("Accept"); got != "text/event-stream" {
		t.Errorf("SSE Accept header = %q, want text/event-stream", got)
	}
}

// TestServerClientRefusesRedirects verifies that local client requests never follow HTTP redirects so the server key cannot leak.
func TestServerClientRefusesRedirects(t *testing.T) {
	e, key := benchEngine(t)
	ctx := context.Background()
	// Start the redirect target server first.
	other := newBench(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		serverAnswer(w, r)
	})
	targets := map[string]func(r *http.Request) string{
		"another port": func(r *http.Request) string { return other.server.URL + r.URL.RequestURI() },
		"another host on the same port": func(r *http.Request) string {
			_, port, _ := net.SplitHostPort(r.Host)
			return "http://[::ffff:127.0.0.1]:" + port + r.URL.RequestURI()
		},
	}
	for name, to := range targets {
		for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect} {
			home := newBench(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", to(r))
				w.WriteHeader(status)
				io.WriteString(w, speedMetric+" 99\n")
			})
			r := home.record()
			var refused *ServerError
			if _, err := e.Listed(ctx, r); !errors.As(err, &refused) || refused.Status != status {
				t.Errorf("%s, %d: Listed() err = %v", name, status, err)
			}
			e.follow(ctx, r, "model-a", func(p Progress) { t.Errorf("%s, %d: unexpected SSE progress %+v", name, status, p) })
			if speed := e.metric(ctx, r, "model-a", speedMetric); speed != 0 {
				t.Errorf("%s, %d: metric() = %v, want 0", name, status, speed)
			}
			if e.healthy(ctx, r) {
				t.Errorf("%s, %d: healthy() = true, want false", name, status)
			}
			if found, ok := probe(ctx, spot{root: r.Root(), port: r.Port, client: local}); ok {
				t.Errorf("%s, %d: probe() = %+v, want false", name, status, found)
			}
			hops := home.taken()
			if len(hops) != 5 {
				t.Fatalf("%s, %d: recorded requests = %+v, want 5", name, status, hops)
			}
			for _, h := range hops[:3] {
				if got := h.header.Get("Authorization"); got != "Bearer "+key {
					t.Errorf("%s, %d: %s got Authorization = %q", name, status, h.path, got)
				}
			}
			if hops := other.taken(); len(hops) != 0 {
				t.Errorf("%s, %d: redirect target received requests: %+v", name, status, hops)
			}
		}
	}
}
