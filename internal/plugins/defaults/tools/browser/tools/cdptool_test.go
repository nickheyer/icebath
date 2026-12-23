package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// keyedAddress is a synthetic cloud browser address containing credentials in userinfo, path, and query.
const keyedAddress = "wss://user-a:pass-secret-a@cloud.example/" + pathToken + "/devtools/browser/x?token=key-secret-a"

// unparsedAddress is a malformed keyed address that the websocket library echoes verbatim on failure.
const unparsedAddress = "wss://user-a:pass-secret-a@[::1/devtools/browser/" + pathToken + "?token=key-secret-a"

// browserConfig returns a fresh default profile config with browser settings registered.
func browserConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	browserconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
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

// captureLog redirects zerolog output to a buffer until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&logged)
	t.Cleanup(func() { log.Logger = was })
	return &logged
}

// fakeBrowser starts a loopback DevTools WebSocket server that rejects every command with a protocol error containing keyedAddress.
func fakeBrowser(t *testing.T) string {
	t.Helper()
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var command struct {
				ID int64 `json:"id"`
			}
			if conn.ReadJSON(&command) != nil {
				return
			}
			answer := map[string]any{"id": command.ID, "error": map[string]any{"code": -32000, "message": "Cannot reach " + keyedAddress}}
			if conn.WriteJSON(answer) != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/devtools/browser/" + pathToken + "?token=key-secret-a"
}

// resultError extracts the error message from a browser_cdp JSON result and fails if any synthetic secret leaks.
func resultError(t *testing.T, result string) string {
	t.Helper()
	for _, secret := range endpointSecrets {
		if strings.Contains(result, secret) {
			t.Errorf("result leaked secret %s: %s", secret, result)
		}
	}
	var decoded struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(result), &decoded); err != nil {
		t.Fatalf("result %s is not valid JSON: %v", result, err)
	}
	return decoded.Error
}

// Verify that failed browser_cdp calls redact query keys, path tokens, and passwords in error responses and logs.
func TestCDPFailuresShowNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	logged := captureLog(t)
	_, socket := browser.Dial(context.Background(), none, unparsedAddress, 0)
	if socket == nil {
		t.Fatal("expected dial failure for malformed address")
	}
	for _, c := range []struct {
		err  error
		lead string
	}{
		{fmt.Errorf("Timed out waiting for response to %s: %w", keyedAddress, context.DeadlineExceeded), "CDP call timed out after 30s: "},
		{&browser.ProtocolError{Code: -32000, Message: "Cannot navigate to " + keyedAddress}, "CDP error -32000: Cannot navigate to wss://"},
		{fmt.Errorf("Target.attachToTarget failed: %w", &browser.ProtocolError{Code: -32602, Message: "No target at " + keyedAddress}),
			"Target.attachToTarget failed: CDP error -32602: "},
		{socket, "WebSocket error talking to CDP at wss://"},
		{fmt.Errorf("Target.attachToTarget did not return a sessionId at %s", keyedAddress), "Target.attachToTarget did not return"},
		{errors.New("refused at " + keyedAddress), "Unexpected error: refused at wss://"},
	} {
		said := resultError(t, r.cdpFailed(cfg, keyedAddress, "Page.navigate", 30, c.err))
		if !strings.HasPrefix(said, c.lead) || !strings.Contains(said, "cloud.example") && !strings.Contains(said, "[::1") {
			t.Errorf("failure %v returned %q, want prefix %q and host", c.err, said, c.lead)
		}
	}
	text := logged.String()
	for _, secret := range endpointSecrets {
		if strings.Contains(text, secret) {
			t.Errorf("log leaked secret %s: %s", secret, text)
		}
	}
	if !strings.Contains(text, "browser_cdp unexpected error") {
		t.Errorf("unexpected failure was not logged: %s", text)
	}
}

// Verify that a failing page-URL probe logs the dial error with all credentials redacted.
func TestPageProbeLogShowsNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	logged := captureLog(t)
	if page := r.privatePage(context.Background(), cfg, unparsedAddress, ""); page != unverified {
		t.Fatalf("unreachable browser returned page %q, want %q", page, unverified)
	}
	text := logged.String()
	for _, secret := range endpointSecrets {
		if strings.Contains(text, secret) {
			t.Errorf("log leaked secret %s: %s", secret, text)
		}
	}
	if !strings.Contains(text, "page-URL probe failed") || !strings.Contains(text, "[::1") {
		t.Errorf("log missing expected failure details: %s", text)
	}
}

// Verify that protocol errors echoing a keyed address are redacted on both fresh connections and supervisor frame calls.
func TestCDPProtocolErrorsShowNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	endpoint := fakeBrowser(t)
	r.live.set(cfg.Profile(), endpoint, endpoint)
	call := &tools.Call{Name: CDP, Args: map[string]any{"method": "Browser.getVersion"}, Env: &tools.Env{Config: cfg}}
	if said := resultError(t, r.cdp(context.Background(), call)); !strings.HasPrefix(said, "CDP error -32000: Cannot reach wss://") {
		t.Errorf("fresh call error = %q", said)
	}
	s, err := newSupervisor(none, cfg.Profile(), "task-a", endpoint, browserconfig.MustRespond, time.Second, r.sayer(cfg), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := browser.Dial(context.Background(), none, endpoint, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	s.conn = conn
	s.frames.set(frameInfo{FrameID: "frame-a", Session: "session-a", OOPIF: true})
	r.supervisors.byTask["task-a"] = s
	said := resultError(t, r.viaSupervisor(call, "task-a", "frame-a", "Page.reload", map[string]any{}, 5*time.Second))
	if !strings.HasPrefix(said, "CDP call via supervisor failed: CDP error -32000: Cannot reach wss://") {
		t.Errorf("supervisor call error = %q", said)
	}
}

// Verify that failed discovery and unreachable WebSocket errors redact path tokens and query keys while preserving the host.
func TestCDPEndpointErrorsShowNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	logged := captureLog(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	gone := strings.TrimPrefix(closed.URL, "http://")
	closed.Close()
	for _, c := range []struct{ endpoint, lead string }{
		{"http://" + gone + "/" + pathToken + "?token=key-secret-a", `CDP endpoint is not a WebSocket URL: "http://` + gone + `/***?token=***"`},
		{"ws://" + gone + "/" + pathToken + "?token=key-secret-a", "WebSocket error talking to CDP at ws://" + gone + "/***?token=***: "},
	} {
		r.live.set(cfg.Profile(), c.endpoint, c.endpoint)
		call := &tools.Call{Name: CDP, Args: map[string]any{"method": "Browser.getVersion", "timeout": 5.0}, Env: &tools.Env{Config: cfg}}
		if said := resultError(t, r.cdp(context.Background(), call)); !strings.HasPrefix(said, c.lead) {
			t.Errorf("browser_cdp on %s returned %q, want prefix %q", c.endpoint, said, c.lead)
		}
	}
	text := logged.String()
	for _, secret := range endpointSecrets {
		if strings.Contains(text, secret) {
			t.Errorf("log leaked secret %s: %s", secret, text)
		}
	}
	if !strings.Contains(text, "browser: CDP discovery failed, using raw endpoint") {
		t.Errorf("failed discovery was not logged: %s", text)
	}
}

// Verify that page text in CDP results and supervisor dialogs is redacted for the profile regardless of the redaction toggle, while
// declared binary paths remain untouched.
func TestPageTextIsMaskedForTheProfile(t *testing.T) {
	cfg := redactingConfig(t, false)
	held(t, cfg, "vault-pass-c3", "source-pass-d4")
	const vendor = "ghp_a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
	page := "typed vault-pass-c3 beside source-pass-d4 and " + vendor
	result, _ := redactResult(cfg.Profile(), map[string]any{"text": page, "data": page, "nested": []any{map[string]any{page: page}}},
		alwaysBinary()["Page.captureScreenshot"], nil, 0).(map[string]any)
	if result["data"] != page {
		t.Errorf("declared binary path was modified to %q", result["data"])
	}
	dialog := pendingDialog{ID: "d-1", Type: "prompt", Message: page, DefaultPrompt: page}.view(cfg.Profile())
	closed := dialogRecord{ID: "d-1", Type: "prompt", Message: page}.view(cfg.Profile())
	shown, err := json.Marshal([]any{result["text"], result["nested"], dialog, closed})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"vault-pass-c3", "source-pass-d4", vendor} {
		if strings.Contains(string(shown), secret) {
			t.Errorf("page text leaked secret %s: %s", secret, shown)
		}
	}
	if !strings.Contains(string(shown), "typed ") || dialog["message"] != dialog["default_prompt"] || closed["message"] != dialog["message"] {
		t.Errorf("page text dropped non-secret content: %s", shown)
	}
}

// Verify that supervisor dialog views mask embedded API keys while keeping surrounding text.
func TestSupervisorDialogsShowNoKey(t *testing.T) {
	cfg := browserConfig(t)
	key := "sk-" + "SUPERVISORDIALOGSECRET1234567890"
	view := watched{
		Pending: []pendingDialog{{ID: "d1", Type: "prompt", Message: "Enter API key " + key, DefaultPrompt: key, OpenedAt: 1, Session: "session-1"}},
		Recent:  []dialogRecord{{ID: "d2", Type: "alert", Message: "Recent key " + key, OpenedAt: 1, ClosedAt: 2, ClosedBy: "agent"}},
		Tree:    map[string]any{"top": map[string]any{"frame_id": "f1", "url": "about:blank", "origin": "null", "is_oopif": false}},
		Active:  true,
	}.view(cfg.Profile())
	shown, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(shown), "SUPERVISORDIALOGSECRET") {
		t.Errorf("dialogs leaked secret key: %s", shown)
	}
	pending, _ := view["pending_dialogs"].([]any)
	recent, _ := view["recent_dialogs"].([]any)
	if len(pending) != 1 || len(recent) != 1 {
		t.Fatalf("unexpected dialog counts: %s", shown)
	}
	open, _ := pending[0].(map[string]any)
	closed, _ := recent[0].(map[string]any)
	for field, head := range map[string]string{"message": "Enter API key sk-", "default_prompt": "sk-"} {
		if said, _ := open[field].(string); !strings.HasPrefix(said, head) {
			t.Errorf("open dialog %s = %q, want prefix %q", field, said, head)
		}
	}
	if said, _ := closed["message"].(string); !strings.HasPrefix(said, "Recent key sk-") {
		t.Errorf("closed dialog message = %q", said)
	}
}
