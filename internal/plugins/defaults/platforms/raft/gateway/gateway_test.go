package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	raftconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	raftterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// rig bundles test config, hooks, terminals, and the Raft platform.
type rig struct {
	cfg       *config.Config
	hooks     *hooks.Hooks
	terminals *terminal.Terminal
	platform  gateway.Platform
}

func rigged(t *testing.T, values map[string]any) *rig {
	t.Helper()
	r := &rig{}
	r.cfg = gatewaytest.Config(t, func(cfg *config.Config) {
		raftconfig.Register(cfg)
		r.hooks = hooks.New(cfg)
		r.terminals = terminal.New(cfg, r.hooks)
	}, values)
	t.Cleanup(func() { r.terminals.Close() })
	r.platform = gatewaytest.Platform(t, func(registry *gateway.Registry) {
		r.hooks.Register(Register(registry, r.terminals))
		raftterminal.Register(&r.terminals.Registry)
	})
	return r
}

// ask sends an HTTP request to the Raft listener and decodes its JSON response.
func ask(t *testing.T, method, address, token string, body []byte) (int, map[string]any) {
	t.Helper()
	request, err := http.NewRequest(method, address, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set(tokenHeader, token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	var out map[string]any
	json.Unmarshal(raw, &out)
	return response.StatusCode, out
}

func TestRaft(t *testing.T) {
	os.Unsetenv("RAFT_PROFILE")
	t.Setenv("OPENAI_API_KEY", "test-secret-not-for-raft")
	type started struct {
		found string
		args  []string
		env   []string
	}
	ran, ended := make(chan started, 1), make(chan struct{})
	beforeLocate, beforeRun := locate, run
	locate = func(string, map[string]string) string { return "/opt/raft/bin/raft" }
	run = func(ctx context.Context, _ *terminal.Supervisor, found string, args, env []string, _ func(string)) error {
		ran <- started{found, args, env}
		<-ctx.Done()
		close(ended)
		return ctx.Err()
	}
	t.Cleanup(func() { locate, run = beforeLocate, beforeRun })
	r := rigged(t, map[string]any{raftconfig.Profile: "agent-a", raftconfig.MaxBody: 300})
	link, heard := gatewaytest.Link(t, r.cfg, r.platform)
	conn, err := r.platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			conn.Close()
		}
	})

	// Bridge starts with profile, wake endpoint, generated token, and filtered environment.
	bridge := <-ran
	if bridge.found != "/opt/raft/bin/raft" || len(bridge.args) != 8 ||
		strings.Join(bridge.args[:7], " ") != "--profile agent-a agent bridge --wake-adapter wake-channel --wake-channel-endpoint" {
		t.Fatalf("unexpected bridge invocation: %s %q", bridge.found, bridge.args)
	}
	endpoint := bridge.args[7]
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") || !strings.HasSuffix(endpoint, "/wake") || strings.Contains(endpoint, ":0/") {
		t.Fatalf("unexpected wake endpoint %q", endpoint)
	}
	base := strings.TrimSuffix(endpoint, "/wake")
	token := ""
	for _, pair := range bridge.env {
		if value, ok := strings.CutPrefix(pair, "RAFT_CHANNEL_TOKEN="); ok {
			token = value
		}
		if strings.HasPrefix(pair, "OPENAI_API_KEY=") {
			t.Errorf("bridge received filtered env var %q", pair)
		}
	}
	if len(token) < 32 || !slices.Contains(bridge.env, "RAFT_PROFILE=agent-a") {
		t.Fatalf("unexpected bridge token %q in %d env vars", token, len(bridge.env))
	}

	// /health responds without authentication.
	if status, health := ask(t, http.MethodGet, base+"/health", "", nil); status != 200 || health["status"] != "ok" || health["platform"] != "raft" ||
		health["runtimeSession"] != "default" || health["activity"].(map[string]any)["queueSize"] != float64(0) {
		t.Errorf("health answered %d %v", status, health)
	}
	// Wake hints require the bridge token, reject content fields, and queue a wake prompt.
	if status, body := ask(t, http.MethodPost, endpoint, "", []byte(`{"eventId":"e0"}`)); status != 401 || body["error"] != "unauthorized" {
		t.Errorf("unauthenticated wake returned %d %v", status, body)
	}
	if status, _ := ask(t, http.MethodPost, endpoint, token+"x", []byte(`{"eventId":"e0"}`)); status != 401 {
		t.Errorf("wrong-token wake returned %d", status)
	}
	if status, body := ask(t, http.MethodPost, endpoint, token, []byte(`{"eventId":"e1","attemptId":"a1"}`)); status != 202 || body["ok"] != true ||
		body["runtimeSession"] != "default" {
		t.Errorf("valid wake returned %d %v", status, body)
	}
	got := heard.Next(t)
	if got.ID != "e1" || got.Chat.ID != "default" || got.Chat.Kind != gateway.Direct || got.From.ID != "raft-bridge" || got.From.Bot || !got.Waits ||
		!got.Mentioned || !strings.HasPrefix(got.Text, "Raft wake hint received.") {
		t.Errorf("unexpected wake message: %+v", got)
	}
	for body, want := range map[string]string{`{"eventId":"e2","detail":{"Preview":"secret"}}`: "content_not_allowed",
		`{"eventId":"e2","items":[{"text":"x"}]}`: "content_not_allowed", `[1]`: "invalid_payload", `{`: "invalid_json"} {
		if status, answer := ask(t, http.MethodPost, endpoint, token, []byte(body)); status != 400 || answer["error"] != want {
			t.Errorf("wake payload %s returned %d %v, want %s", body, status, answer, want)
		}
	}
	if status, body := ask(t, http.MethodPost, endpoint, token, bytes.Repeat([]byte(" "), 400)); status != 413 || body["error"] != "payload_too_large" {
		t.Errorf("oversized wake returned %d %v", status, body)
	}
	// Empty wake bodies succeed and receive a generated ID.
	if status, _ := ask(t, http.MethodPost, endpoint, token, nil); status != 202 {
		t.Errorf("empty wake returned %d", status)
	}
	if bare := heard.Next(t); !strings.HasPrefix(bare.ID, "raft-wake-") {
		t.Errorf("unexpected wake ID: %+v", bare)
	}
	if status, _ := ask(t, http.MethodGet, endpoint, token, nil); status != 405 {
		t.Errorf("GET wake path returned %d, want 405", status)
	}
	if status, _ := ask(t, http.MethodGet, base+"/elsewhere", token, nil); status != 404 {
		t.Errorf("unknown path returned %d, want 404", status)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("rejected wake reached agent: %+v", stray)
	default:
	}

	// Raft session hooks enqueue activity; other platforms are ignored.
	ctx := context.Background()
	inTurn := hooks.WithTurn(ctx, hooks.Turn{Session: "s1", ID: "t1", Platform: "raft"})
	failure, why := "tool_error", "raft: not signed in"
	r.hooks.Fire(ctx, r.cfg, hooks.SessionStarted{Session: "s1", Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.SessionStarted{Session: "s2", Platform: "telegram"})
	r.hooks.Fire(ctx, r.cfg, hooks.Prompt{Session: "s1", Turn: "t1", Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.Prompt{Session: "s1", Turn: "t1", Platform: "raft"})
	if blocked := r.hooks.PreToolCall(inTurn, r.cfg, hooks.ToolCall{Call: hooks.Call{Tool: "terminal", Args: map[string]any{"command": "raft inbox, all"},
		Session: "s1", Turn: "t1"}}); blocked.Block != "" || blocked.Approve != nil || blocked.Args != nil {
		t.Errorf("activity hook modified PreToolCall result: %+v", blocked)
	}
	r.hooks.PreToolCall(hooks.WithTurn(ctx, hooks.Turn{Platform: "telegram"}), r.cfg, hooks.ToolCall{Call: hooks.Call{Tool: "terminal", Session: "s2", Turn: "t9"}})
	// Events inside a known Raft turn are captured even without Platform set.
	r.hooks.Fire(ctx, r.cfg, hooks.ToolDone{Outcome: hooks.Outcome{Call: hooks.Call{Tool: "terminal", Session: "s1", Turn: "t1"}, Result: "{}",
		Duration: 12, Status: "error", ErrorType: &failure, ErrorMessage: &why}})
	r.hooks.Fire(ctx, r.cfg, hooks.ToolDone{Outcome: hooks.Outcome{Call: hooks.Call{Tool: "read_file", Session: "s1", Turn: "t1"},
		Result: strings.Repeat("x", 5000), Duration: 3, Status: "ok"}})
	r.hooks.Fire(ctx, r.cfg, hooks.Answered{Session: "s1", Turn: "t1", Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.TurnEnded{Session: "s1", Turn: "t1", Completed: true, Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.TurnEnded{Session: "s1", Turn: "t2", Interrupted: true, Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.Finalized{Session: "s1", Platform: "raft"})
	// External /activity posts validate against raft-activity.v1.
	reported := map[string]any{"schema": "raft-activity.v1", "eventId": "x1", "sessionId": "s1", "hookEventName": "Notification", "status": "ok",
		"occurredAt": "2026-01-02T03:04:05Z", "durationMs": 7.9}
	post := func(event map[string]any) (int, map[string]any) {
		raw, _ := json.Marshal(event)
		return ask(t, http.MethodPost, base+"/activity", token, raw)
	}
	if status, body := post(reported); status != 202 || body["ok"] != true {
		t.Errorf("valid /activity returned %d %v", status, body)
	}
	for change, want := range map[string]string{"schema": "unsupported activity event schema", "zzz": "activity event field zzz is not allowed",
		"eventId": "activity event eventId must be a safe non-empty string", "status": "activity event status must be ok|error",
		"durationMs": "activity event durationMs must be a non-negative number", "toolInput": "activity event toolInput must be a string"} {
		broken := map[string]any{}
		for name, value := range reported {
			broken[name] = value
		}
		broken[change] = map[string]any{"schema": "other", "zzz": true, "eventId": "has\nnewline", "status": "fine", "durationMs": -1, "toolInput": 5}[change]
		if status, body := post(broken); status != 400 || body["error"] != want {
			t.Errorf("invalid /activity (%s) returned %d %v", change, status, body)
		}
	}
	if status, _ := ask(t, http.MethodGet, base+"/activity/drain", "", nil); status != 401 {
		t.Errorf("unauthenticated drain returned %d", status)
	}
	status, first := ask(t, http.MethodGet, base+"/activity/drain?max=3", token, nil)
	_, rest := ask(t, http.MethodGet, base+"/activity/drain", token, nil)
	if status != 200 || first["schema"] != "raft-activity-drain.v1" || first["dropped"] != float64(0) || len(first["events"].([]any)) != 3 {
		t.Fatalf("unexpected first drain response: %d %v", status, first)
	}
	events := append(first["events"].([]any), rest["events"].([]any)...)
	var names []string
	for _, each := range events {
		event := each.(map[string]any)
		names = append(names, event["hookEventName"].(string))
		if event["schema"] != "raft-activity.v1" || event["sessionId"] != "s1" || event["eventId"] == "" || event["occurredAt"] == "" {
			t.Errorf("invalid drained event: %v", event)
		}
	}
	if strings.Join(names, " ") != "SessionStart UserPromptSubmit PreToolUse PostToolUseFailure PostToolUse Stop Stop SessionEnd Notification" {
		t.Fatalf("unexpected event sequence: %q", names)
	}
	at := func(i int) map[string]any { return events[i].(map[string]any) }
	if before := at(2); before["toolName"] != "terminal" || before["toolInput"] != `{"command": "raft inbox, all"}` || before["status"] != "ok" {
		t.Errorf("unexpected PreToolUse event: %v", before)
	}
	if failed := at(3); failed["status"] != "error" || failed["errorClass"] != "tool_error" || failed["toolOutput"] != why || failed["durationMs"] != float64(12) {
		t.Errorf("unexpected PostToolUseFailure event: %v", failed)
	}
	if long := at(4); len(long["toolOutput"].(string)) != 4096 || long["toolOutputTruncated"] != true || long["truncated"] != true {
		t.Errorf("unexpected truncation: len=%d truncated=%v", len(long["toolOutput"].(string)), long["truncated"])
	}
	if stopped := at(6); stopped["status"] != "error" || stopped["errorClass"] != "interrupted" {
		t.Errorf("unexpected interrupted Stop event: %v", stopped)
	}
	if told := at(8); told["durationMs"] != float64(7) {
		t.Errorf("unexpected reported Notification event: %v", told)
	}
	if _, empty := ask(t, http.MethodGet, base+"/activity/drain", token, nil); len(empty["events"].([]any)) != 0 {
		t.Errorf("drain returned duplicate events: %v", empty)
	}

	// HintOf and terminal environment expose the configured Raft profile.
	if hint := r.platform.HintOf(r.cfg); !strings.Contains(hint, "raft --profile agent-a profile show") || strings.Contains(hint, "{profile}") {
		t.Errorf("unexpected HintOf: %q", hint)
	}
	if env := r.terminals.ChildEnv(r.cfg, nil); env["RAFT_PROFILE"] != "agent-a" {
		t.Errorf("commands run with RAFT_PROFILE=%q", env["RAFT_PROFILE"])
	}
	if values, unset := r.terminals.Forward(r.cfg, nil); values["RAFT_PROFILE"] != "agent-a" || slices.Contains(unset, "RAFT_PROFILE") {
		t.Errorf("unexpected sandbox Forward: values=%v unset=%v", values, unset)
	}

	// Closing connection stops bridge; disabling Raft clears RAFT_PROFILE and hooks.
	conn.Close()
	closed = true
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("bridge did not stop after Close")
	}
	if err := r.cfg.Set(gatewayconfig.Enabled(raftconfig.Name), false); err != nil {
		t.Fatal(err)
	}
	if env := r.terminals.ChildEnv(r.cfg, nil); env["RAFT_PROFILE"] != "" {
		t.Errorf("expected empty RAFT_PROFILE when disabled, got %q", env["RAFT_PROFILE"])
	}
	if values, unset := r.terminals.Forward(r.cfg, nil); values["RAFT_PROFILE"] != "" || !slices.Contains(unset, "RAFT_PROFILE") {
		t.Errorf("expected RAFT_PROFILE unset when disabled: values=%v unset=%v", values, unset)
	}
	if set := r.hooks.Has(r.cfg, hooks.PreToolCall); set {
		t.Error("expected Raft hooks disabled when platform is off")
	}
}

func TestRaftQueue(t *testing.T) {
	q := &queue{limit: 3}
	for i := range 5 {
		if err := q.push(activity("Stop", "s"+string(rune('0'+i)), details{})); err != nil {
			t.Fatal(err)
		}
	}
	if q.size() != 3 {
		t.Fatalf("queue size = %d, want 3", q.size())
	}
	got := q.drain(2)
	events := got["events"].([]any)
	if got["dropped"] != 2 || len(events) != 2 || events[0].(map[string]any)["sessionId"] != "s2" || q.size() != 1 {
		t.Errorf("unexpected first drain %v, size=%d", got, q.size())
	}
	if again := q.drain(0); again["dropped"] != 0 || len(again["events"].([]any)) != 1 {
		t.Errorf("unexpected second drain %v", again)
	}
	// Unsafe session IDs and tool names are sanitized or omitted.
	if event := activity("Stop", "not safe\n", details{tool: "bad tool!", errorClass: "ok.class"}); event["sessionId"] != "unknown" || event["toolName"] != nil ||
		event["errorClass"] != "ok.class" {
		t.Errorf("unexpected sanitized event: %v", event)
	}
	if text, _ := spaced(map[string]any{"b": []any{1, "x,y:z"}, "a": "q\"u:o,te"}); text != `{"a": "q\"u:o,te", "b": [1, "x,y:z"]}` {
		t.Errorf("JSON is spaced as %s", text)
	}
}

// TestRaftProgram runs a mock raft script to verify restarts, wake delivery, and SIGTERM shutdown.
func TestRaftProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock raft script requires POSIX shell")
	}
	dir := t.TempDir()
	seen, script := filepath.Join(dir, "seen"), filepath.Join(dir, "raft")
	// Install SIGTERM trap before logging startup so shutdown signals are never missed.
	source := "#!/bin/sh\ntrap \"echo ended >> '" + seen + "'; exit 0\" TERM\necho \"$RAFT_PROFILE $RAFT_CHANNEL_TOKEN $*\" >> '" + seen + "'\n" +
		"if [ \"$(wc -l < '" + seen + "')\" -eq 1 ]; then echo 'profile is not signed in' >&2; exit 3; fi\n" +
		"while :; do sleep 0.1; done\n"
	if err := os.WriteFile(script, []byte(source), 0o700); err != nil {
		t.Fatal(err)
	}
	r := rigged(t, map[string]any{raftconfig.Profile: "agent-b", raftconfig.Program: script, raftconfig.Path: "hints", raftconfig.Session: "ops"})
	link, heard := gatewaytest.Link(t, r.cfg, r.platform)
	conn, err := r.platform.Connect(context.Background(), link)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { conn.Close() }) })
	lines := func() []string {
		raw, _ := os.ReadFile(seen)
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	for deadline := time.Now().Add(20 * time.Second); len(lines()) < 2; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("bridge did not restart after exit 3; runs=%q", lines())
		}
	}
	ran := strings.Fields(lines()[1])
	if len(ran) != 10 || ran[0] != "agent-b" || strings.Join(ran[2:9], " ") != "--profile agent-b agent bridge --wake-adapter wake-channel --wake-channel-endpoint" ||
		!strings.HasSuffix(ran[9], "/hints") {
		t.Fatalf("unexpected bridge args: %q", ran)
	}
	if status, body := ask(t, http.MethodPost, ran[9], ran[1], []byte(`{"messageId":42}`)); status != 202 || body["runtimeSession"] != "ops" {
		t.Errorf("wake request returned %d %v", status, body)
	}
	if got := heard.Next(t); got.ID != "42" || got.Chat.ID != "ops" {
		t.Errorf("unexpected wake message: %+v", got)
	}
	once.Do(func() { conn.Close() })
	if last := lines(); last[len(last)-1] != "ended" {
		t.Errorf("bridge did not receive SIGTERM: %q", last)
	}
	select {
	case err := <-heard.Lost:
		t.Errorf("unexpected connection loss: %v", err)
	default:
	}
}
