package msgraph

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	msgraphconfig "github.com/lotekrelay/icebath/v2/internal/msgraph/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	graph "github.com/lotekrelay/icebath/v2/pkg/msgraph"
)

// graphToken and graphSecret are synthetic test credentials.
const (
	graphToken  = "graph-token-0001"
	graphSecret = "graph-secret-0001"
)

// TestOursIsGraphsOrigin verifies that bearer tokens are restricted to Graph's exact scheme, host, and effective port.
func TestOursIsGraphsOrigin(t *testing.T) {
	for _, c := range []struct {
		graph, address string
		ours           bool
	}{
		{"https://graph.example.test/v1.0", "https://graph.example.test/v1.0/me", true},
		{"https://graph.example.test/v1.0", "https://GRAPH.example.test:443/beta/items?$skiptoken=a", true},
		{"https://graph.example.test:443/v1.0", "https://graph.example.test/v1.0/me", true},
		{"https://graph.example.test/v1.0", "http://graph.example.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "https://graph.example.test:8443/v1.0/me", false},
		{"https://graph.example.test/v1.0", "https://graph.example.test.evil.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "https://evil.test/graph.example.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "//graph.example.test/v1.0/me", false},
		{"https://graph.example.test/v1.0", "", false},
	} {
		client := &Client{creds: Credentials{Graph: c.graph}}
		if got := client.ours(c.address); got != c.ours {
			t.Errorf("ours(%q) for Graph URL %q = %v", c.address, c.graph, got)
		}
	}
}

// tap wraps a net.Listener to capture plaintext bytes read before TLS decryption.
type tap struct {
	net.Listener
	mu   *sync.Mutex
	wire *bytes.Buffer
}

func (l tap) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return tapped{Conn: conn, tap: l}, nil
}

// tapped is a single accepted connection on a tap.
type tapped struct {
	net.Conn
	tap tap
}

func (c tapped) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.tap.mu.Lock()
	c.tap.wire.Write(p[:n])
	c.tap.mu.Unlock()
	return n, err
}

// graphVisit records the path and Authorization header of a test server request.
type graphVisit struct {
	path, authorization string
}

// graphDesk is a test HTTP server recording requests and serving token and paginated item responses.
type graphDesk struct {
	server *httptest.Server

	mu     sync.Mutex
	next   string
	visits []graphVisit
}

func (d *graphDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body)
	d.mu.Lock()
	d.visits = append(d.visits, graphVisit{path: r.URL.Path, authorization: r.Header.Get("Authorization")})
	next := d.next
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/tenant-a/oauth2/v2.0/token":
		io.WriteString(w, `{"access_token":"`+graphToken+`","expires_in":3600}`)
	case "/v1.0/items":
		json.NewEncoder(w).Encode(map[string]any{"value": []string{"first"}, "@odata.nextLink": next})
	default:
		json.NewEncoder(w).Encode(map[string]any{"value": []string{strings.TrimPrefix(r.URL.Path, "/v1.0/")}})
	}
}

// took returns and clears all requests recorded since the previous call.
func (d *graphDesk) took() []graphVisit {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := d.visits
	d.visits = nil
	return out
}

// TestCollectSendsTheTokenOnlyToGraph verifies that @odata.nextLink pagination sends bearer tokens only to Graph's origin
// and leaks no secrets in plaintext.
func TestCollectSendsTheTokenOnlyToGraph(t *testing.T) {
	var mu sync.Mutex
	wire := &bytes.Buffer{}
	home := &graphDesk{}
	home.server = httptest.NewUnstartedServer(home)
	home.server.Listener = tap{Listener: home.server.Listener, mu: &mu, wire: wire}
	home.server.StartTLS()
	t.Cleanup(home.server.Close)
	other := &graphDesk{}
	other.server = httptest.NewServer(other)
	t.Cleanup(other.server.Close)
	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: home.server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", roots)
	cfg := config.New(t.TempDir())
	graph := New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for key, value := range map[string]any{msgraphconfig.TenantID: "tenant-a", msgraphconfig.ClientID: "client-a",
		msgraphconfig.ClientSecret: graphSecret, msgraphconfig.Authority: home.server.URL, msgraphconfig.GraphURL: home.server.URL + "/v1.0"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	client, err := graph.Client(cfg)
	if err != nil {
		t.Fatal(err)
	}
	port := home.server.URL[strings.LastIndexByte(home.server.URL, ':')+1:]
	for _, c := range []struct {
		name, next string
		// lands is the expected destination server (nil if rejected), and keyed indicates whether the token should be sent.
		lands *graphDesk
		keyed bool
	}{
		{"Graph origin", home.server.URL + "/v1.0/second", home, true},
		{"another port", other.server.URL + "/v1.0/second", other, false},
		{"another host on the same port", "https://[::ffff:127.0.0.1]:" + port + "/v1.0/second", home, false},
		{"plain HTTP on Graph host and port", "http://127.0.0.1:" + port + "/v1.0/second", nil, false},
	} {
		home.mu.Lock()
		home.next = c.next
		home.mu.Unlock()
		items, err := client.Collect(context.Background(), "/items", nil)
		visits := map[*graphDesk][]graphVisit{home: home.took(), other: other.took()}
		first := visits[home]
		for len(first) > 0 && first[0].path == "/tenant-a/oauth2/v2.0/token" {
			first = first[1:]
		}
		if len(first) == 0 || first[0].path != "/v1.0/items" || first[0].authorization != "Bearer "+graphToken {
			t.Errorf("%s: unexpected first-page requests: %+v", c.name, visits[home])
			continue
		}
		visits[home] = first[1:]
		if c.lands == nil {
			if err == nil {
				t.Errorf("%s: expected error, got %d items", c.name, len(items))
			}
		} else if err != nil || len(items) != 2 || string(items[1]) != `"second"` {
			t.Errorf("%s: unexpected collection result items=%q err=%v", c.name, items, err)
		}
		for desk, taken := range visits {
			for _, v := range taken {
				if desk != c.lands || v.path != "/v1.0/second" || (v.authorization == "Bearer "+graphToken) != c.keyed ||
					!c.keyed && v.authorization != "" {
					t.Errorf("%s: unexpected request %+v", c.name, v)
				}
			}
		}
		mu.Lock()
		seen := wire.String()
		mu.Unlock()
		if strings.Contains(seen, graphToken) || strings.Contains(seen, graphSecret) {
			t.Errorf("%s: token or secret appeared in plaintext wire capture", c.name)
		}
	}
}

type wantStub []Want

func (w wantStub) Wants(*config.Config) []Want { return w }

func TestPassKeepsPausedOwnedProfileAndSkipsUnowned(t *testing.T) {
	for _, tc := range []struct {
		name     string
		owned    bool
		wantPost bool
	}{
		{name: "paused owned profile still reconciles", owned: true, wantPost: true},
		{name: "unowned profile is skipped", owned: false, wantPost: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var subMethods []string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/tenant-a/oauth2/v2.0/token":
					io.WriteString(w, `{"access_token":"`+graphToken+`","expires_in":3600}`)
				case "/v1.0/subscriptions":
					mu.Lock()
					subMethods = append(subMethods, r.Method)
					mu.Unlock()
					if r.Method == http.MethodPost {
						w.WriteHeader(http.StatusCreated)
						json.NewEncoder(w).Encode(map[string]any{
							"id":                 "sub-1",
							"expirationDateTime": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
						})
						return
					}
					io.WriteString(w, `{"value":[]}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

			roots := filepath.Join(t.TempDir(), "roots.pem")
			if err := os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SSL_CERT_FILE", roots)

			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
			t.Setenv(config.ManagedSystemEnv, "")
			cfg := config.New(dir)
			t.Cleanup(func() { cfg.Close() })
			g := New(cfg, nil)
			rn := runner.New(cfg, nil, &sessions.Registry{}, nil)
			t.Cleanup(func() { rn.Close() })
			if err := cfg.Load(); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Use("default"); err != nil {
				t.Fatal(err)
			}
			for key, value := range map[string]any{
				msgraphconfig.TenantID:        "tenant-a",
				msgraphconfig.ClientID:        "client-a",
				msgraphconfig.ClientSecret:    graphSecret,
				msgraphconfig.Authority:       srv.URL,
				msgraphconfig.GraphURL:        srv.URL + "/v1.0",
				msgraphconfig.NotificationURL: "https://notify.example.test/graph",
			} {
				if err := cfg.Set(key, value); err != nil {
					t.Fatal(err)
				}
			}
			rn.Pausing(func(string) string { return "emergency stop" })
			if tc.owned {
				g.Scheduling(rn.Scheduling, rn.Shifted)
			} else {
				g.Scheduling(func(string) bool { return false }, rn.Shifted)
			}
			g.Register(wantStub{{
				Owner:    "test:sub",
				Title:    "Test subscription",
				Resource: "users",
				Changes:  []string{"created"},
			}})

			g.pass(t.Context())

			mu.Lock()
			got := append([]string(nil), subMethods...)
			mu.Unlock()
			sawWrite := false
			for _, m := range got {
				if m == http.MethodPost || m == http.MethodPatch {
					sawWrite = true
				}
			}
			if sawWrite != tc.wantPost {
				t.Fatalf("subscription methods = %q, saw POST/PATCH = %v, want %v", got, sawWrite, tc.wantPost)
			}
			if !tc.owned && len(got) != 0 {
				t.Fatalf("unowned profile contacted /subscriptions with %q", got)
			}
		})
	}
}

type blockingTaker struct {
	wants   []Want
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (b *blockingTaker) Wants(*config.Config) []Want { return b.wants }

func (b *blockingTaker) Take(_ context.Context, _ *config.Config, _ string, _ []graph.Notification) error {
	b.calls.Add(1)
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return nil
}

func TestStopWaitsForInFlightServeAndBlocksFurtherNotifications(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	g := New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(msgraphconfig.AllowedSources, []string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := update(t.Context(), cfg, func(state *State) error {
		state.Subscriptions["sub-1"] = &Subscription{ID: "sub-1", Owner: "test:sub", Resource: "users", Secret: "secret-1", Status: Active,
			Expires: time.Now().Add(time.Hour)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	taker := &blockingTaker{
		wants:   []Want{{Owner: "test:sub", Title: "Test", Resource: "users", Changes: []string{"created"}}},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	g.Register(taker)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/graph", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		rec := httptest.NewRecorder()
		g.Serve(rec, req, cfg)
		return rec
	}

	serveDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		serveDone <- post(`{"value":[{"id":"n-1","subscriptionId":"sub-1","clientState":"secret-1","resource":"users/1","lifecycleEvent":"subscriptionRemoved"}]}`)
	}()
	select {
	case <-taker.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not reach Taker")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- g.Stop("default") }()
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned while Serve was still in-flight: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(taker.release)
	rec1 := <-serveDone
	if err := <-stopDone; err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("in-flight Serve status = %d, want 202", rec1.Code)
	}

	rec2 := post(`{"value":[{"id":"n-2","subscriptionId":"sub-1","clientState":"secret-1","resource":"users/1","lifecycleEvent":"subscriptionRemoved"}]}`)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("Serve after Stop status = %d, want 503", rec2.Code)
	}
	if taker.calls.Load() != 1 {
		t.Fatalf("Taker calls after Stop = %d, want 1", taker.calls.Load())
	}
	g.mu.Lock()
	spawned := len(g.lifecycles)
	g.mu.Unlock()
	if spawned != 0 {
		t.Fatalf("lifecycles spawned after Stop = %d, want 0", spawned)
	}

	if err := g.Use("default"); err != nil {
		t.Fatalf("Use failed: %v", err)
	}
	rec3 := post(`{"value":[{"id":"n-3","subscriptionId":"sub-1","clientState":"secret-1","resource":"users/1","changeType":"created"}]}`)
	if rec3.Code != http.StatusAccepted || taker.calls.Load() != 2 {
		t.Fatalf("Serve after Use = status %d, calls %d; want 202 and 2", rec3.Code, taker.calls.Load())
	}

	// After Watch exits, relay refuses to spawn new lifecycle goroutines.
	wctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := g.Watch(wctx); err != nil {
		t.Fatalf("Watch failed: %v", err)
	}
	g.relay(cfg, []graph.Notification{{Subscription: "sub-1", Lifecycle: graph.Removed}})
	g.mu.Lock()
	afterWatch := len(g.lifecycles)
	g.mu.Unlock()
	if afterWatch != 0 {
		t.Fatalf("lifecycles spawned after Watch closed = %d, want 0", afterWatch)
	}
}
