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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	raftconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	raftterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal"
)

// Everything Raft registers with, on settings of the test's own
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

// Asks the listener and gives what it answered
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
	t.Setenv("OPENAI_API_KEY", "not for the raft program")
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

	// The raft program is run to pass hints on: as the profile, to the listener, with the token it shows and none of icebath's credentials
	bridge := <-ran
	if bridge.found != "/opt/raft/bin/raft" || len(bridge.args) != 8 ||
		strings.Join(bridge.args[:7], " ") != "--profile agent-a agent bridge --wake-adapter wake-channel --wake-channel-endpoint" {
		t.Fatalf("the raft program was run as %s %q", bridge.found, bridge.args)
	}
	endpoint := bridge.args[7]
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") || !strings.HasSuffix(endpoint, "/wake") || strings.Contains(endpoint, ":0/") {
		t.Fatalf("hints are sent to %q", endpoint)
	}
	base := strings.TrimSuffix(endpoint, "/wake")
	token := ""
	for _, pair := range bridge.env {
		if value, ok := strings.CutPrefix(pair, "RAFT_CHANNEL_TOKEN="); ok {
			token = value
		}
		if strings.HasPrefix(pair, "OPENAI_API_KEY=") {
			t.Errorf("the raft program was handed %q", pair)
		}
	}
	if len(token) < 32 || !slices.Contains(bridge.env, "RAFT_PROFILE=agent-a") {
		t.Fatalf("the raft program was handed the token %q among %d variables", token, len(bridge.env))
	}

	// Raft asks how the listener is without showing anything
	if status, health := ask(t, http.MethodGet, base+"/health", "", nil); status != 200 || health["status"] != "ok" || health["platform"] != "raft" ||
		health["runtimeSession"] != "default" || health["activity"].(map[string]any)["queueSize"] != float64(0) {
		t.Errorf("health answered %d %v", status, health)
	}
	// A hint needs the token, says nothing of what waits, and reaches the agent as word that something waits, which can wait itself
	if status, body := ask(t, http.MethodPost, endpoint, "", []byte(`{"eventId":"e0"}`)); status != 401 || body["error"] != "unauthorized" {
		t.Errorf("a hint without the token answered %d %v", status, body)
	}
	if status, _ := ask(t, http.MethodPost, endpoint, token+"x", []byte(`{"eventId":"e0"}`)); status != 401 {
		t.Errorf("a hint with a wrong token answered %d", status)
	}
	if status, body := ask(t, http.MethodPost, endpoint, token, []byte(`{"eventId":"e1","attemptId":"a1"}`)); status != 202 || body["ok"] != true ||
		body["runtimeSession"] != "default" {
		t.Errorf("a hint answered %d %v", status, body)
	}
	got := heard.Next(t)
	if got.ID != "e1" || got.Chat.ID != "default" || got.Chat.Kind != gateway.Direct || got.From.ID != "raft-bridge" || got.From.Bot || !got.Waits ||
		!got.Mentioned || !strings.HasPrefix(got.Text, "Raft wake hint received.") {
		t.Errorf("the hint came as %+v", got)
	}
	for body, want := range map[string]string{`{"eventId":"e2","detail":{"Preview":"the secret words"}}`: "content_not_allowed",
		`{"eventId":"e2","items":[{"text":"x"}]}`: "content_not_allowed", `[1]`: "invalid_payload", `{`: "invalid_json"} {
		if status, answer := ask(t, http.MethodPost, endpoint, token, []byte(body)); status != 400 || answer["error"] != want {
			t.Errorf("the hint %s answered %d %v, want %s", body, status, answer, want)
		}
	}
	if status, body := ask(t, http.MethodPost, endpoint, token, bytes.Repeat([]byte(" "), 400)); status != 413 || body["error"] != "payload_too_large" {
		t.Errorf("a hint too large answered %d %v", status, body)
	}
	// A hint that names no id is given one, and one that says nothing at all is still a hint
	if status, _ := ask(t, http.MethodPost, endpoint, token, nil); status != 202 {
		t.Errorf("a hint that says nothing answered %d", status)
	}
	if bare := heard.Next(t); !strings.HasPrefix(bare.ID, "raft-wake-") {
		t.Errorf("a hint without an id came as %+v", bare)
	}
	if status, _ := ask(t, http.MethodGet, endpoint, token, nil); status != 405 {
		t.Errorf("asking for the path of hints answered %d", status)
	}
	if status, _ := ask(t, http.MethodGet, base+"/elsewhere", token, nil); status != 404 {
		t.Errorf("a path nothing is at answered %d", status)
	}
	select {
	case stray := <-heard.Messages:
		t.Errorf("a hint that was refused reached the agent: %+v", stray)
	default:
	}

	// What the agent does in a session of Raft waits for Raft to ask, and what it does elsewhere does not
	ctx := context.Background()
	inTurn := hooks.WithTurn(ctx, hooks.Turn{Session: "s1", ID: "t1", Platform: "raft"})
	failure, why := "tool_error", "raft: not signed in"
	r.hooks.Fire(ctx, r.cfg, hooks.SessionStarted{Session: "s1", Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.SessionStarted{Session: "s2", Platform: "telegram"})
	r.hooks.Fire(ctx, r.cfg, hooks.Prompt{Session: "s1", Turn: "t1", Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.Prompt{Session: "s1", Turn: "t1", Platform: "raft"})
	if blocked := r.hooks.PreToolCall(inTurn, r.cfg, hooks.ToolCall{Call: hooks.Call{Tool: "terminal", Args: map[string]any{"command": "raft inbox, all"},
		Session: "s1", Turn: "t1"}}); blocked.Block != "" || blocked.Approve != nil || blocked.Args != nil {
		t.Errorf("watching a tool call answered %+v", blocked)
	}
	r.hooks.PreToolCall(hooks.WithTurn(ctx, hooks.Turn{Platform: "telegram"}), r.cfg, hooks.ToolCall{Call: hooks.Call{Tool: "terminal", Session: "s2", Turn: "t9"}})
	// What fires inside a turn of Raft without saying where it runs is known by the turn
	r.hooks.Fire(ctx, r.cfg, hooks.ToolDone{Outcome: hooks.Outcome{Call: hooks.Call{Tool: "terminal", Session: "s1", Turn: "t1"}, Result: "{}",
		Duration: 12, Status: "error", ErrorType: &failure, ErrorMessage: &why}})
	r.hooks.Fire(ctx, r.cfg, hooks.ToolDone{Outcome: hooks.Outcome{Call: hooks.Call{Tool: "read_file", Session: "s1", Turn: "t1"},
		Result: strings.Repeat("x", 5000), Duration: 3, Status: "ok"}})
	r.hooks.Fire(ctx, r.cfg, hooks.Answered{Session: "s1", Turn: "t1", Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.TurnEnded{Session: "s1", Turn: "t1", Completed: true, Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.TurnEnded{Session: "s1", Turn: "t2", Interrupted: true, Platform: "raft"})
	r.hooks.Fire(ctx, r.cfg, hooks.Finalized{Session: "s1", Platform: "raft"})
	// The raft program reports what an agent did as well, and only what is well formed is taken
	reported := map[string]any{"schema": "raft-activity.v1", "eventId": "x1", "sessionId": "s1", "hookEventName": "Notification", "status": "ok",
		"occurredAt": "2026-01-02T03:04:05Z", "durationMs": 7.9}
	post := func(event map[string]any) (int, map[string]any) {
		raw, _ := json.Marshal(event)
		return ask(t, http.MethodPost, base+"/activity", token, raw)
	}
	if status, body := post(reported); status != 202 || body["ok"] != true {
		t.Errorf("a report answered %d %v", status, body)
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
			t.Errorf("a report with a wrong %s answered %d %v", change, status, body)
		}
	}
	if status, _ := ask(t, http.MethodGet, base+"/activity/drain", "", nil); status != 401 {
		t.Errorf("asking for what the agent did without the token answered %d", status)
	}
	status, first := ask(t, http.MethodGet, base+"/activity/drain?max=3", token, nil)
	_, rest := ask(t, http.MethodGet, base+"/activity/drain", token, nil)
	if status != 200 || first["schema"] != "raft-activity-drain.v1" || first["dropped"] != float64(0) || len(first["events"].([]any)) != 3 {
		t.Fatalf("the first events came as %d %v", status, first)
	}
	events := append(first["events"].([]any), rest["events"].([]any)...)
	var names []string
	for _, each := range events {
		event := each.(map[string]any)
		names = append(names, event["hookEventName"].(string))
		if event["schema"] != "raft-activity.v1" || event["sessionId"] != "s1" || event["eventId"] == "" || event["occurredAt"] == "" {
			t.Errorf("an event came as %v", event)
		}
	}
	if strings.Join(names, " ") != "SessionStart UserPromptSubmit PreToolUse PostToolUseFailure PostToolUse Stop Stop SessionEnd Notification" {
		t.Fatalf("the events came as %q", names)
	}
	at := func(i int) map[string]any { return events[i].(map[string]any) }
	if before := at(2); before["toolName"] != "terminal" || before["toolInput"] != `{"command": "raft inbox, all"}` || before["status"] != "ok" {
		t.Errorf("the tool call came as %v", before)
	}
	if failed := at(3); failed["status"] != "error" || failed["errorClass"] != "tool_error" || failed["toolOutput"] != why || failed["durationMs"] != float64(12) {
		t.Errorf("the failed tool call came as %v", failed)
	}
	if long := at(4); len(long["toolOutput"].(string)) != 4096 || long["toolOutputTruncated"] != true || long["truncated"] != true {
		t.Errorf("a long result came with %d characters, %v", len(long["toolOutput"].(string)), long["truncated"])
	}
	if stopped := at(6); stopped["status"] != "error" || stopped["errorClass"] != "interrupted" {
		t.Errorf("the turn that was stopped came as %v", stopped)
	}
	if told := at(8); told["durationMs"] != float64(7) {
		t.Errorf("the report came as %v", told)
	}
	if _, empty := ask(t, http.MethodGet, base+"/activity/drain", token, nil); len(empty["events"].([]any)) != 0 {
		t.Errorf("events were handed over twice: %v", empty)
	}

	// The agent is told which profile to run the raft program as, and its commands are handed it
	if hint := r.platform.HintOf(r.cfg); !strings.Contains(hint, "raft --profile agent-a profile show") || strings.Contains(hint, "{profile}") {
		t.Errorf("the agent is told %q", hint)
	}
	if env := r.terminals.ChildEnv(r.cfg, nil); env["RAFT_PROFILE"] != "agent-a" {
		t.Errorf("commands run with RAFT_PROFILE=%q", env["RAFT_PROFILE"])
	}
	if values, unset := r.terminals.Forward(r.cfg, nil); values["RAFT_PROFILE"] != "agent-a" || slices.Contains(unset, "RAFT_PROFILE") {
		t.Errorf("a sandbox is handed %v and rid of %v", values, unset)
	}

	// The raft program ends with the connection, and a profile with Raft turned off hands its commands nothing
	conn.Close()
	closed = true
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the raft program still ran after the connection was closed")
	}
	if err := r.cfg.Set(gatewayconfig.Enabled(raftconfig.Name), false); err != nil {
		t.Fatal(err)
	}
	if env := r.terminals.ChildEnv(r.cfg, nil); env["RAFT_PROFILE"] != "" {
		t.Errorf("with Raft turned off commands run with RAFT_PROFILE=%q", env["RAFT_PROFILE"])
	}
	if values, unset := r.terminals.Forward(r.cfg, nil); values["RAFT_PROFILE"] != "" || !slices.Contains(unset, "RAFT_PROFILE") {
		t.Errorf("with Raft turned off a sandbox is handed %v and rid of %v", values, unset)
	}
	if set := r.hooks.Has(r.cfg, hooks.PreToolCall); set {
		t.Error("with Raft turned off its sessions are still watched")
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
		t.Fatalf("the queue holds %d events", q.size())
	}
	got := q.drain(2)
	events := got["events"].([]any)
	if got["dropped"] != 2 || len(events) != 2 || events[0].(map[string]any)["sessionId"] != "s2" || q.size() != 1 {
		t.Errorf("the oldest came as %v, %d left", got, q.size())
	}
	if again := q.drain(0); again["dropped"] != 0 || len(again["events"].([]any)) != 1 {
		t.Errorf("the rest came as %v", again)
	}
	// What a session is called is only told when it is safe to show
	if event := activity("Stop", "not safe\n", details{tool: "bad tool!", errorClass: "ok.class"}); event["sessionId"] != "unknown" || event["toolName"] != nil ||
		event["errorClass"] != "ok.class" {
		t.Errorf("an event with unsafe names came as %v", event)
	}
	if text, _ := spaced(map[string]any{"b": []any{1, "x,y:z"}, "a": "q\"u:o,te"}); text != `{"a": "q\"u:o,te", "b": [1, "x,y:z"]}` {
		t.Errorf("JSON is spaced as %s", text)
	}
}

// The raft program is really run, with a script of the test's own in its place: one that ends is started again, hints it could pass
// on arrive, and it is told to end with the connection
func TestRaftProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for the raft program is a shell script")
	}
	dir := t.TempDir()
	seen, script := filepath.Join(dir, "seen"), filepath.Join(dir, "raft")
	// It is ready to be told to end before it says that it runs, so being told the moment it said so is heard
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
			t.Fatalf("the raft program was not started again after it ended; it ran as %q", lines())
		}
	}
	ran := strings.Fields(lines()[1])
	if len(ran) != 10 || ran[0] != "agent-b" || strings.Join(ran[2:9], " ") != "--profile agent-b agent bridge --wake-adapter wake-channel --wake-channel-endpoint" ||
		!strings.HasSuffix(ran[9], "/hints") {
		t.Fatalf("the raft program ran as %q", ran)
	}
	if status, body := ask(t, http.MethodPost, ran[9], ran[1], []byte(`{"messageId":42}`)); status != 202 || body["runtimeSession"] != "ops" {
		t.Errorf("a hint answered %d %v", status, body)
	}
	if got := heard.Next(t); got.ID != "42" || got.Chat.ID != "ops" {
		t.Errorf("the hint came as %+v", got)
	}
	once.Do(func() { conn.Close() })
	if last := lines(); last[len(last)-1] != "ended" {
		t.Errorf("the raft program was not told to end: %q", last)
	}
	select {
	case err := <-heard.Lost:
		t.Errorf("the connection was given up: %v", err)
	default:
	}
}
