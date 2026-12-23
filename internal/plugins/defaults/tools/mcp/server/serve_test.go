package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type slowStore struct {
	sessions.Store
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *slowStore) Get(ctx context.Context, id string) (*sessionsv1.Session, error) {
	if id == "sess-1" {
		s.once.Do(func() { close(s.entered) })
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &sessionsv1.Session{Id: id, Profile: "default"}, nil
	}
	return &sessionsv1.Session{Id: id, Profile: "default"}, nil
}

func (s *slowStore) Subscribe() (<-chan []string, func()) {
	ch := make(chan []string)
	return ch, func() { close(ch) }
}

type slowRegistrant struct{ store sessions.Store }

func (r slowRegistrant) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": r.store}
}

// TestBridgeDoesNotHoldServiceLockDuringApprovalDrain verifies that creating a bridge drains waiting approvals off the service mutex
// while permissions_list_open still waits for its own profile's drain before listing open prompts.
func TestBridgeDoesNotHoldServiceLockDuringApprovalDrain(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_NO_CONFIRM", "")
	cfg := config.New(dir)
	sess := sessions.New(cfg, nil)
	store := &slowStore{entered: make(chan struct{}), release: make(chan struct{})}
	sess.Register(slowRegistrant{store: store})
	checks := approvals.New(cfg, &auxiliary.Auxiliary{}, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	for _, name := range []string{"default", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	checks.Watch("sess-1", func() {})
	promptCtx, stopPrompt := context.WithCancel(context.Background())
	promptDone := make(chan struct{})
	go func() {
		defer close(promptDone)
		checks.Confirm(promptCtx, approvals.Context{Session: "sess-1", Config: cfg, Viewer: true}, "reset", "confirm reset")
	}()
	t.Cleanup(func() {
		stopPrompt()
		<-promptDone
	})
	deadline := time.Now().Add(5 * time.Second)
	for len(checks.Waiting()["sess-1"]) == 0 {
		select {
		case <-promptDone:
			t.Fatal("Confirm returned before registering a waiting prompt")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for approval prompt to register")
		}
		runtime.Gosched()
	}

	svc := &service{config: cfg, sessions: &sess.Registry, approvals: checks, bridges: map[string]*bridge{}}
	t.Cleanup(func() {
		svc.mu.Lock()
		for _, b := range svc.bridges {
			b.stop()
		}
		svc.mu.Unlock()
	})

	// First profile's Bridge call creates the bridge and returns without waiting on slowStore.Get.
	if _, err := svc.Bridge(context.Background(), &mcpv1.BridgeRequest{Profile: "default", Name: "events_poll"}); err != nil {
		t.Fatalf("first Bridge failed: %v", err)
	}
	// Wait until the first profile's background watcher is blocked inside slowStore.Get.
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background approval drain to start")
	}

	// Second profile's Bridge call must succeed immediately while profile 1's drain is blocked.
	secondDone := make(chan error, 1)
	go func() {
		_, err := svc.Bridge(context.Background(), &mcpv1.BridgeRequest{Profile: "other", Name: "events_poll"})
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("second profile Bridge failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(store.release)
		t.Fatal("second profile Bridge blocked while first profile approval drain was in progress")
	}

	// Unblock slowStore.Get and verify permissions_list_open sees the drained prompt.
	close(store.release)
	resp, err := svc.Bridge(context.Background(), &mcpv1.BridgeRequest{Profile: "default", Name: "permissions_list_open"})
	if err != nil {
		t.Fatalf("permissions_list_open failed: %v", err)
	}
	var parsed struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(resp.GetResult()), &parsed); err != nil {
		t.Fatalf("decode permissions_list_open response: %v", err)
	}
	if parsed.Count != 1 {
		t.Fatalf("permissions_list_open count = %d, want 1", parsed.Count)
	}
}

// TestRefusalKeepsToolsOnWebAddresses verifies that tools restricted to web URLs refuse local files, Windows paths and other schemes in
// any of their values, accept web addresses and bare host names, take data: URLs only where allowed, and that other tools pass.
func TestRefusalKeepsToolsOnWebAddresses(t *testing.T) {
	for _, c := range []struct {
		tool    string
		args    map[string]any
		refused bool
	}{
		{"browser_navigate", map[string]any{"url": "https://example.test/a"}, false},
		{"browser_navigate", map[string]any{"url": "localhost:8080"}, false},
		{"browser_navigate", map[string]any{"url": "file:///etc/passwd"}, true},
		{"browser_navigate", map[string]any{"url": `C:\Windows\win.ini`}, true},
		{"browser_navigate", map[string]any{"url": "/etc/hosts"}, true},
		{"browser_navigate", map[string]any{"url": "data:text/html,hi"}, true},
		{"browser_navigate", map[string]any{}, false},
		{"web_extract", map[string]any{"urls": []any{"https://a.test", "~/notes.txt"}}, true},
		{"vision_analyze", map[string]any{"image_url": "data:image/png;base64,AAAA"}, false},
		{"terminal", map[string]any{"url": "file:///etc/passwd"}, false},
	} {
		if got := refusal(c.tool, c.args); (got != "") != c.refused {
			t.Errorf("refusal(%s, %v) = %q, want refused %v", c.tool, c.args, got, c.refused)
		}
	}
}

// TestBridgeToolsDeclareTheirArguments verifies that bridge tool schemas list their arguments with types, defaults and required names,
// that permissions_respond decisions map to approval choices, and that speech output paths are dropped from client calls.
func TestBridgeToolsDeclareTheirArguments(t *testing.T) {
	schemas := map[string]string{}
	for _, tool := range bridgeTools() {
		schemas[tool.GetName()] = tool.GetSchema()
	}
	for name, want := range map[string]string{
		"messages_read": `{"properties":{"limit":{"default":50,"type":"integer"},"session_key":{"type":"string"}},"required":["session_key"],` +
			`"type":"object"}`,
		"permissions_list_open": `{"properties":{},"type":"object"}`,
	} {
		if schemas[name] != want {
			t.Errorf("%s schema = %s, want %s", name, schemas[name], want)
		}
	}
	if len(schemas) != 10 {
		t.Errorf("bridge tools = %d, want 10", len(schemas))
	}
	for said, want := range map[string]string{"allow-once": approvals.Once, "allow-always": approvals.Always, "deny": approvals.Deny} {
		if got, ok := decisionChoice(said); !ok || got != want {
			t.Errorf("decisionChoice(%q) = %q, %v, want %q", said, got, ok, want)
		}
	}
	if _, ok := decisionChoice("maybe"); ok {
		t.Error("decisionChoice accepted maybe")
	}
	if got := droppedArgs()["text_to_speech"]; !slices.Equal(got, []string{"output_path"}) {
		t.Errorf("dropped text_to_speech arguments = %v, want output_path", got)
	}
}
