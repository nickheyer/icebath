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

	"github.com/nickheyer/icebath/v2/internal/browser"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// keyedAddress is a synthetic cloud browser address with a key in each place a cloud browser may carry one
const keyedAddress = "wss://user-a:pass-secret-a@cloud.example/" + pathToken + "/devtools/browser/x?token=key-secret-a"

// unparsedAddress is a keyed address that does not parse, which the websocket library repeats whole in its failure
const unparsedAddress = "wss://user-a:pass-secret-a@[::1/devtools/browser/" + pathToken + "?token=key-secret-a"

// browserConfig returns the settings of a fresh default profile with the browser settings registered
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

// captureLog sends every log line to the buffer it returns until the test ends
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logged bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&logged)
	t.Cleanup(func() { log.Logger = was })
	return &logged
}

// fakeBrowser starts a loopback DevTools websocket that answers every command with a protocol error whose message repeats the keyed
// address. It returns the websocket address with a path token and a key in the query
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

// resultError returns the error text of a browser_cdp result and fails the test when the result shows a synthetic key
func resultError(t *testing.T, result string) string {
	t.Helper()
	for _, secret := range endpointSecrets {
		if strings.Contains(result, secret) {
			t.Errorf("the result shows %s: %s", secret, result)
		}
	}
	var decoded struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(result), &decoded); err != nil {
		t.Fatalf("the result %s is not JSON: %v", result, err)
	}
	return decoded.Error
}

// Each kind of failed browser_cdp call gives its error with the query key, the path token and the password masked wherever the endpoint
// or a failure repeats them, and the unexpected kind logs the masked text too
func TestCDPFailuresShowNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	logged := captureLog(t)
	_, socket := browser.Dial(context.Background(), none, unparsedAddress, 0)
	if socket == nil {
		t.Fatal("an address that does not parse was dialed")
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
			t.Errorf("the failure %v gives %q, want it to start with %q and name the host", c.err, said, c.lead)
		}
	}
	text := logged.String()
	for _, secret := range endpointSecrets {
		if strings.Contains(text, secret) {
			t.Errorf("the log shows %s: %s", secret, text)
		}
	}
	if !strings.Contains(text, "browser_cdp unexpected error") {
		t.Errorf("the unexpected failure was not logged: %s", text)
	}
}

// The page-URL probe that cannot reach the browser logs the dial failure with the query key, the path token and the password masked
func TestPageProbeLogShowsNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	logged := captureLog(t)
	if page := r.privatePage(context.Background(), cfg, unparsedAddress, ""); page != unverified {
		t.Fatalf("a browser that cannot be reached gives the page %q", page)
	}
	text := logged.String()
	for _, secret := range endpointSecrets {
		if strings.Contains(text, secret) {
			t.Errorf("the log shows %s: %s", secret, text)
		}
	}
	if !strings.Contains(text, "page-URL probe failed") || !strings.Contains(text, "[::1") {
		t.Errorf("the log does not tell the failure: %s", text)
	}
}

// A browser that answers with a protocol error repeating a keyed address gives that error masked, on a fresh connection and through the
// supervisor session of a frame alike
func TestCDPProtocolErrorsShowNoKey(t *testing.T) {
	cfg := browserConfig(t)
	r := &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}
	endpoint := fakeBrowser(t)
	r.live.set(cfg.Profile(), endpoint, endpoint)
	call := &tools.Call{Name: CDP, Args: map[string]any{"method": "Browser.getVersion"}, Env: &tools.Env{Config: cfg}}
	if said := resultError(t, r.cdp(context.Background(), call)); !strings.HasPrefix(said, "CDP error -32000: Cannot reach wss://") {
		t.Errorf("a fresh call gives %q", said)
	}
	s, err := newSupervisor(none, cfg.Profile(), "task-a", endpoint, browserconfig.MustRespond, time.Second, r.sayer(cfg))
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
		t.Errorf("a call through the supervisor gives %q", said)
	}
}

// browser_cdp on an attached endpoint whose discovery fails, which leaves the raw http address, and on a websocket where nothing listens
// gives its error with the path token and the query key masked and still names the host, and the discovery logs neither of them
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
			t.Errorf("browser_cdp on %s gives %q, want it to start with %q", c.endpoint, said, c.lead)
		}
	}
	text := logged.String()
	for _, secret := range endpointSecrets {
		if strings.Contains(text, secret) {
			t.Errorf("the log shows %s: %s", secret, text)
		}
	}
	if !strings.Contains(text, "browser: CDP discovery failed, using raw endpoint") {
		t.Errorf("the failed discovery was not logged: %s", text)
	}
}

// Text a page or the browser wrote reaches the agent masked for the profile whatever its redaction switch says: a value the vault filled,
// a value a secret source applied and a vendor key, in the text, the keys and the nested values of a CDP result and in the open and
// closed dialogs of the supervisor, while a declared binary path keeps its bytes
func TestPageTextIsMaskedForTheProfile(t *testing.T) {
	cfg := redactingConfig(t, false)
	held(t, cfg, "vault-pass-c3", "source-pass-d4")
	const vendor = "ghp_a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
	page := "typed vault-pass-c3 beside source-pass-d4 and " + vendor
	result, _ := redactResult(cfg.Profile(), map[string]any{"text": page, "data": page, "nested": []any{map[string]any{page: page}}},
		alwaysBinary["Page.captureScreenshot"], nil, 0).(map[string]any)
	if result["data"] != page {
		t.Errorf("the declared binary path became %q", result["data"])
	}
	dialog := pendingDialog{ID: "d-1", Type: "prompt", Message: page, DefaultPrompt: page}.view(cfg.Profile())
	closed := dialogRecord{ID: "d-1", Type: "prompt", Message: page}.view(cfg.Profile())
	shown, err := json.Marshal([]any{result["text"], result["nested"], dialog, closed})
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"vault-pass-c3", "source-pass-d4", vendor} {
		if strings.Contains(string(shown), secret) {
			t.Errorf("the page text shows %s: %s", secret, shown)
		}
	}
	if !strings.Contains(string(shown), "typed ") || dialog["message"] != dialog["default_prompt"] || closed["message"] != dialog["message"] {
		t.Errorf("the page text lost what is no secret: %s", shown)
	}
}

// What the supervisor saw shows a key a page wrote into an open dialog's message and default prompt, and into a closed dialog's message,
// masked to its head and tail, the words around it kept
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
		t.Errorf("the dialogs show the key: %s", shown)
	}
	pending, _ := view["pending_dialogs"].([]any)
	recent, _ := view["recent_dialogs"].([]any)
	if len(pending) != 1 || len(recent) != 1 {
		t.Fatalf("the dialogs show as %s", shown)
	}
	open, _ := pending[0].(map[string]any)
	closed, _ := recent[0].(map[string]any)
	for field, head := range map[string]string{"message": "Enter API key sk-", "default_prompt": "sk-"} {
		if said, _ := open[field].(string); !strings.HasPrefix(said, head) {
			t.Errorf("the open dialog's %s shows as %q", field, said)
		}
	}
	if said, _ := closed["message"].(string); !strings.HasPrefix(said, "Recent key sk-") {
		t.Errorf("the closed dialog's message shows as %q", said)
	}
}
