package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
)

// TestRedirectedReportsWhetherTheClientReceives verifies that a client's redirect replaces the server's unless the server's OAuth client
// pins a redirect port, and says which happened, so a sign-in never waits for a callback the client will not receive.
func TestRedirectedReportsWhetherTheClientReceives(t *testing.T) {
	client := "http://127.0.0.1:9/callback"
	pinned := map[string]any{"url": "https://mcp.example.test/mcp", "oauth": map[string]any{"client_id": "client-a", "redirect_port": 8765}}
	if out, applied := redirected(pinned, client); applied || table(out["oauth"])["redirect_uri"] != nil {
		t.Errorf("redirected() with a pinned port = (%v, %v), want the server's redirect kept", out, applied)
	}
	open := map[string]any{"url": "https://mcp.example.test/mcp"}
	if out, applied := redirected(open, client); !applied || table(out["oauth"])["redirect_uri"] != client {
		t.Errorf("redirected() = (%v, %v), want the client's redirect", out, applied)
	}
}

// TestProbeRetriesTransientInitialFailure verifies that a probe retries an initial transient connection failure and succeeds on the next attempt.
func TestProbeRetriesTransientInitialFailure(t *testing.T) {
	var attempts atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
					return
				}
			}
			http.Error(w, "starting up", http.StatusServiceUnavailable)
			return
		}
		var msg mcp.Message
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if msg.IsNotification() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := `{}`
		switch msg.Method {
		case mcp.MethodInitialize:
			result = `{"protocolVersion":"` + mcp.HandshakeVersion + `","capabilities":{"tools":{}},"serverInfo":{"name":"stub","version":"1"}}`
		case mcp.MethodToolsList:
			result = `{"tools":[{"name":"echo","description":"Echoes text.","inputSchema":{"type":"object"}}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(msg.ID) + `,"result":` + result + `}`))
	}))
	t.Cleanup(stub.Close)

	m, cfg, _ := managed(t, "")
	raw := map[string]any{"url": stub.URL + "/mcp", "skip_preflight": true}
	probe, err := m.Probe(context.Background(), cfg, "flaky", raw, 10*time.Second, nil)
	if err != nil {
		t.Fatalf("Probe failed after transient first connection failure: %v", err)
	}
	if !echoed(probe) {
		t.Fatalf("probe tools = %+v, want echo", probe.Tools)
	}
	if attempts.Load() < 2 {
		t.Fatalf("expected retry after first failure, saw %d requests", attempts.Load())
	}
}

// TestSignInProbeHonorsConfiguredConnectTimeout verifies that sign-in probes keep a configured connect_timeout above 30s and retain initial retries.
func TestSignInProbeHonorsConfiguredConnectTimeout(t *testing.T) {
	m, cfg, _ := managed(t, "")
	p := m.pool(cfg)
	raw := map[string]any{"url": "https://mcp.example.test/mcp", "connect_timeout": 60}
	srv := m.probeServer(p, cfg, "slow", "", raw, 0, 2*time.Minute, nil)
	if srv.spec.ConnectTimeout != 60*time.Second {
		t.Fatalf("ConnectTimeout = %v, want 60s", srv.spec.ConnectTimeout)
	}
	if srv.spec.LoginTimeout != 2*time.Minute {
		t.Fatalf("LoginTimeout = %v, want 2m", srv.spec.LoginTimeout)
	}
	if srv.retries != maxInitialRetries {
		t.Fatalf("retries = %d, want %d", srv.retries, maxInitialRetries)
	}
}

// TestSigninPrepared verifies ready links, early completion before a link, and the 30s preparation timeout.
func TestSigninPrepared(t *testing.T) {
	t.Run("link ready", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Signin{Login: mcp.NewLogin(), Done: make(chan struct{})}
			go func() {
				time.Sleep(time.Second)
				s.Login.ShowDevice("https://auth.example.test/device", "ABCD-1234")
			}()
			link, code, err := s.Prepared(context.Background())
			if err != nil || link != "https://auth.example.test/device" || code != "ABCD-1234" {
				t.Fatalf("Prepared() = (%q, %q, %v), want device link and code", link, code, err)
			}
		})
	})

	t.Run("finished before link", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Signin{Login: mcp.NewLogin(), Done: make(chan struct{})}
			go func() {
				time.Sleep(time.Second)
				close(s.Done)
			}()
			link, code, err := s.Prepared(context.Background())
			if err != nil || link != "" || code != "" {
				t.Fatalf("Prepared() = (%q, %q, %v), want empty result and nil error", link, code, err)
			}

			failed := &Signin{Login: mcp.NewLogin(), Done: make(chan struct{})}
			go func() {
				time.Sleep(time.Second)
				failed.Err = errors.New("server refused OAuth")
				failed.Login.Fail(failed.Err)
				close(failed.Done)
			}()
			if _, _, err := failed.Prepared(context.Background()); err == nil || !strings.Contains(err.Error(), "server refused OAuth") {
				t.Fatalf("Prepared() error = %v, want server refusal", err)
			}
		})
	})

	t.Run("timeout expires", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := &Signin{Login: mcp.NewLogin(), Done: make(chan struct{})}
			start := time.Now()
			link, code, err := s.Prepared(context.Background())
			if err == nil || link != "" || code != "" {
				t.Fatalf("Prepared() = (%q, %q, %v), want timeout error", link, code, err)
			}
			if !strings.Contains(err.Error(), "did not appear within") {
				t.Fatalf("Prepared() error = %q, want timeout message", err.Error())
			}
			if elapsed := time.Since(start); elapsed < prepareWait {
				t.Fatalf("elapsed = %v, want at least %v", elapsed, prepareWait)
			}
		})
	})
}

// TestAFinishedSigninIsNotActive verifies that a sign-in that finished, which stays listed a while after, is not found as active, so an
// address pasted for it is answered as for a sign-in that is gone rather than handed to a login nobody waits on, while one still under
// way is found, for its own profile only.
func TestAFinishedSigninIsNotActive(t *testing.T) {
	m := &Servers{}
	running := &Signin{ID: "running", Profile: "default", Login: mcp.NewLogin(), Done: make(chan struct{})}
	finished := &Signin{ID: "finished", Profile: "default", Login: mcp.NewLogin(), Done: make(chan struct{})}
	close(finished.Done)
	m.logins.Store(running.ID, running)
	m.logins.Store(finished.ID, finished)
	if got, ok := m.Signin("default", "running"); !ok || got != running {
		t.Fatalf("Signin(running) = (%v, %t), want the sign-in under way", got, ok)
	}
	if got, ok := m.Signin("work", "running"); ok {
		t.Fatalf("Signin from another profile = %v, want none", got)
	}
	if got, ok := m.Signin("default", "finished"); ok {
		t.Fatalf("Signin(finished) = %v, want none", got)
	}
}
