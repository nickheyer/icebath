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

	"github.com/nickheyer/icebath/v2/internal/config"
)

// speedMetric is the server metric that every redirect body carries. A metric read that parsed a redirect body would return a speed
const speedMetric = "llamacpp:predicted_tokens_seconds"

// hop is one request that a bench server took: the path and the headers
type hop struct {
	path   string
	header http.Header
}

// bench is a loopback test server that records each request and then answers it with its handler
type bench struct {
	server *httptest.Server
	mu     sync.Mutex
	hops   []hop
}

// newBench starts a bench server on 127.0.0.1 that answers each request with answer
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

// taken returns the requests that the bench server recorded
func (b *bench) taken() []hop {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]hop(nil), b.hops...)
}

// record returns the server record for a local model server at the bench server port
func (b *bench) record() Record {
	return Record{Port: b.server.Listener.Addr().(*net.TCPAddr).Port}
}

// benchEngine returns an engine with its settings folder in a temporary folder, and the key that its server requests carry
func benchEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	e := New(config.New(t.TempDir()), nil, nil, nil, nil)
	key, err := e.key()
	if err != nil {
		t.Fatal(err)
	}
	return e, key
}

// serverAnswer answers each route like a llama.cpp server with model-a loaded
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

// TestServerRequestsCarryTheKey checks that the model list, the event stream and the metrics reach the local model server with the
// server key
func TestServerRequestsCarryTheKey(t *testing.T) {
	e, key := benchEngine(t)
	home := newBench(t, serverAnswer)
	ctx := context.Background()
	listed, err := e.Listed(ctx, home.record())
	if err != nil || len(listed) != 1 || listed[0].ID != "model-a" || listed[0].Status != "loaded" {
		t.Fatalf("the server listed %+v with %v", listed, err)
	}
	var told []Progress
	e.follow(ctx, home.record(), "model-a", func(p Progress) { told = append(told, p) })
	if len(told) != 1 || told[0] != (Progress{Stage: "text_model", Percent: 50}) {
		t.Errorf("the event stream reported %+v", told)
	}
	if speed := e.metric(ctx, home.record(), "model-a", speedMetric); speed != 12.5 {
		t.Errorf("the metrics gave the speed %v", speed)
	}
	hops := home.taken()
	if len(hops) != 3 {
		t.Fatalf("the server took %+v", hops)
	}
	for _, h := range hops {
		if got := h.header.Get("Authorization"); got != "Bearer "+key {
			t.Errorf("%s got Authorization = %q", h.path, got)
		}
	}
	if got := hops[1].header.Get("Accept"); got != "text/event-stream" {
		t.Errorf("the event stream request asked for %q", got)
	}
}

// TestServerClientRefusesRedirects checks that every request through the local client gets a redirect as its answer. The model list
// fails with the redirect status, the event stream reports nothing, the metrics read 0 in place of the speed in the redirect body, the
// health check fails and the probe fails. Neither another loopback port nor another host name on the same port gets a request, so the
// server key stays with the server address
func TestServerClientRefusesRedirects(t *testing.T) {
	e, key := benchEngine(t)
	ctx := context.Background()
	// The other server starts first, so its address is set before a home server can answer a request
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
				t.Errorf("%s, %d: the model list ended with %v", name, status, err)
			}
			e.follow(ctx, r, "model-a", func(p Progress) { t.Errorf("%s, %d: the event stream reported %+v", name, status, p) })
			if speed := e.metric(ctx, r, "model-a", speedMetric); speed != 0 {
				t.Errorf("%s, %d: the metrics gave the speed %v", name, status, speed)
			}
			if e.healthy(ctx, r) {
				t.Errorf("%s, %d: the health check passed", name, status)
			}
			if found, ok := probe(ctx, spot{root: r.Root(), port: r.Port, client: local}); ok {
				t.Errorf("%s, %d: the probe found %+v", name, status, found)
			}
			hops := home.taken()
			if len(hops) != 5 {
				t.Fatalf("%s, %d: the server took %+v", name, status, hops)
			}
			for _, h := range hops[:3] {
				if got := h.header.Get("Authorization"); got != "Bearer "+key {
					t.Errorf("%s, %d: %s got Authorization = %q", name, status, h.path, got)
				}
			}
			if hops := other.taken(); len(hops) != 0 {
				t.Errorf("%s, %d: the other port took %+v", name, status, hops)
			}
		}
	}
}
