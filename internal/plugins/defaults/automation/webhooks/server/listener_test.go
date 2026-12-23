package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
)

// profiled creates a temporary config with webhooks settings registered and the default profile active.
func profiled(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	webhooksconfig.Register(cfg)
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
	return cfg
}

// heard captures a single HTTP request received by a test server.
type heard struct {
	method, path string
	header       http.Header
	body         string
}

// ear records HTTP requests received by a test server.
type ear struct {
	mu    sync.Mutex
	heard []heard
}

// keep records request along with its body.
func (e *ear) keep(request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.heard = append(e.heard, heard{method: request.Method, path: request.URL.Path, header: request.Header.Clone(), body: string(body)})
}

// take returns all recorded requests and clears the slice.
func (e *ear) take() []heard {
	e.mu.Lock()
	defer e.mu.Unlock()
	taken := e.heard
	e.heard = nil
	return taken
}

// elsewhere starts a test server that records requests and returns 202 Accepted.
func elsewhere(t *testing.T) (*httptest.Server, *ear) {
	t.Helper()
	got := &ear{}
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.keep(r)
		answer(w, http.StatusAccepted, map[string]any{"status": statusAccepted})
	}))
	t.Cleanup(target.Close)
	return target, got
}

// redirects lists HTTP redirect status codes that Go's client follows via Location.
var redirects = []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
	http.StatusPermanentRedirect}

// TestTheListenerIsToldAsWritten verifies that the listener binds the expanded address while displaying unexpanded ${NAME} placeholders.
func TestTheListenerIsToldAsWritten(t *testing.T) {
	cfg := profiled(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	at := taken.Addr().String()
	t.Setenv("ICEBATH_TEST_HOOKS", at)
	t.Setenv("ICEBATH_TEST_PUBLIC", "https://never-shown.example.com")
	if err := cfg.Set(webhooksconfig.Address, "${ICEBATH_TEST_HOOKS}"); err != nil {
		t.Fatal(err)
	}
	hooks := &Service{config: cfg, boxes: map[string]func(){}}
	if hooks.wanted() != at {
		t.Fatalf("listener bound to %s", hooks.wanted())
	}
	// Webhook URLs start with the unexpanded listener address.
	record := service{hooks: hooks}.record(context.Background(), cfg, &Hook{Name: "gh"})
	if record.GetUrl() != "http://${ICEBATH_TEST_HOOKS}/p/default/webhooks/gh" {
		t.Fatalf("unexpected webhook URL %s", record.GetUrl())
	}
	// Bind errors display the unexpanded address in logs and the listener status report.
	hooks.listen()
	listening, _, address, written, problem := hooks.standing()
	if listening || address != at || written != "${ICEBATH_TEST_HOOKS}" {
		t.Fatalf("unexpected listener state: listening=%v addr=%s written=%s", listening, address, written)
	}
	if !strings.Contains(problem, "${ICEBATH_TEST_HOOKS}") || strings.Contains(problem, at) || !strings.Contains(problem, "in use") {
		t.Fatalf("unexpected listener problem: %q", problem)
	}
	// Public base URL preserves ${NAME} placeholders without expanding them.
	if err := cfg.Set(webhooksconfig.Public, "${ICEBATH_TEST_PUBLIC}/"); err != nil {
		t.Fatal(err)
	}
	if base := hooks.base(); base != "${ICEBATH_TEST_PUBLIC}" {
		t.Fatalf("unexpected base URL %s", base)
	}
	record = service{hooks: hooks}.record(context.Background(), cfg, &Hook{Name: "gh"})
	if record.GetUrl() != "${ICEBATH_TEST_PUBLIC}/p/default/webhooks/gh" || strings.Contains(record.GetUrl(), "never-shown") {
		t.Fatalf("unexpected webhook URL %s", record.GetUrl())
	}
}

// TestForwardNeverFollowsARedirect verifies that forward preserves headers and body, never follows redirects, and returns 502.
func TestForwardNeverFollowsARedirect(t *testing.T) {
	other, away := elsewhere(t)
	box := &ear{}
	inbox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		box.keep(r)
		status, err := strconv.Atoi(r.URL.Query().Get("status"))
		if err != nil {
			answer(w, http.StatusAccepted, map[string]any{"status": statusAccepted})
			return
		}
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(status)
	}))
	t.Cleanup(inbox.Close)
	_, port, err := net.SplitHostPort(inbox.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// GitLab sends the secret in X-Gitlab-Token, while other senders sign the body or send credentials.
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("X-Gitlab-Token", "secret-a")
	header.Set(hooksig.IcebathHeader, "sha256=signature-a")
	header.Set("Authorization", "Bearer token-a")
	header.Set("Cookie", "sid=cookie-a")
	const event = `{"action": "opened"}`
	const refused = "Profile runner returned a redirect, which the listener does not follow. Retry the request."
	hooks := &Service{}
	at := inbox.URL + path("default", "gh")
	// Without a redirect, the inbox response is returned unchanged.
	if code, reply := hooks.forward(context.Background(), at, header, []byte(event)); code != http.StatusAccepted ||
		reply["status"] != statusAccepted {
		t.Fatalf("forward returned %d %v", code, reply)
	}
	box.take()
	for _, status := range redirects {
		for _, to := range []string{other.URL + "/elsewhere", "http://" + net.JoinHostPort("::ffff:127.0.0.1", port) + "/elsewhere",
			"/elsewhere"} {
			query := url.Values{"status": {strconv.Itoa(status)}, "to": {to}}
			code, reply := hooks.forward(context.Background(), at+"?"+query.Encode(), header, []byte(event))
			reason, _ := reply["reason"].(string)
			if code != http.StatusBadGateway || reply["status"] != statusFailed || reason != refused {
				t.Errorf("%d to %s: forward returned %d %v", status, to, code, reply)
			}
			got := box.take()
			if len(got) != 1 {
				t.Fatalf("%d to %s: inbox received %d requests", status, to, len(got))
			}
			for name := range header {
				if got[0].header.Get(name) != header.Get(name) {
					t.Errorf("%d to %s: inbox got %s = %q, want %q", status, to, name, got[0].header.Get(name), header.Get(name))
				}
			}
			if got[0].method != http.MethodPost || got[0].body != event {
				t.Errorf("%d to %s: inbox got %s %q", status, to, got[0].method, got[0].body)
			}
			if gone := away.take(); len(gone) > 0 {
				t.Errorf("%d to %s: redirect target received %+v", status, to, gone)
			}
		}
	}
}

// TestLoopbackUsesBoundSocketFromListenerStatus verifies that another process judges loopback from the bound socket in listener.json,
// refusing unsigned events when Bound is non-loopback or missing even if Address says localhost.
func TestLoopbackUsesBoundSocketFromListenerStatus(t *testing.T) {
	cfg := profiled(t)
	ctx := t.Context()
	s := &Service{config: cfg, boxes: map[string]func(){}}
	hook := &Hook{Name: "local", Unsigned: true}
	if err := storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		hooks[hook.Name] = hook
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	writeStatus := func(st listenerStatus) {
		t.Helper()
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if err := fsx.Write(s.statusPath(), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Configured Address says localhost, but actual Bound socket is non-loopback: unsigned events must be refused.
	writeStatus(listenerStatus{Address: "localhost:1", Bound: "192.0.2.1:1"})
	if s.loopback() {
		t.Fatal("loopback() = true when status.Bound is 192.0.2.1:1, want false")
	}
	code, reply := s.receive(ctx, cfg, hook.Name, http.Header{}, []byte(`{"ok":true}`))
	if code != http.StatusForbidden || reply["status"] != statusRefused {
		t.Fatalf("receive(non-loopback Bound) = (%d, %v), want 403 refused", code, reply)
	}

	// Status file exists without Bound: refuse unsigned events.
	writeStatus(listenerStatus{Address: "localhost:1"})
	if s.loopback() {
		t.Fatal("loopback() = true when status.Bound is empty, want false")
	}
	code, reply = s.receive(ctx, cfg, hook.Name, http.Header{}, []byte(`{"ok":true}`))
	if code != http.StatusForbidden || reply["status"] != statusRefused {
		t.Fatalf("receive(missing Bound) = (%d, %v), want 403 refused", code, reply)
	}

	// Status file with loopback Bound allows loopback checks.
	writeStatus(listenerStatus{Address: "localhost:1", Bound: "127.0.0.1:1"})
	if !s.loopback() {
		t.Fatal("loopback() = false when status.Bound is 127.0.0.1:1, want true")
	}
}
