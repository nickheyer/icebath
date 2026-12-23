package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// scripted is a mock runner agent that records requests, emits scripted steps, and appends replies to the session store.
type scripted struct {
	store sessions.Store
	mu    sync.Mutex
	// Recorded run requests.
	drove []runner.Request
	// Scripted intermediate steps and final replies keyed by prompt text. Defaults to echoing the input.
	does map[string][]runner.Step
	ends map[string]runner.Reply
	// Optional synchronization gates to pause before emitting steps and before finishing the turn.
	hold, linger chan struct{}
}

func (s *scripted) Sources() []runner.Source { return nil }

func (s *scripted) Drive(ctx context.Context, run *runner.Run) (runner.Reply, error) {
	s.mu.Lock()
	s.drove = append(s.drove, run.Request)
	steps, reply, set := s.does[run.Text], s.ends[run.Text], false
	if _, set = s.ends[run.Text]; !set {
		reply = runner.Reply{Text: "You said: " + run.Text}
	}
	hold, linger := s.hold, s.linger
	s.mu.Unlock()
	reply.Session = run.Session
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return runner.Reply{Session: run.Session, Stopped: true}, nil
		}
	}
	for _, step := range steps {
		if run.Watch != nil {
			run.Watch(step)
		}
	}
	if linger != nil {
		select {
		case <-linger:
		case <-ctx.Done():
			return runner.Reply{Session: run.Session, Stopped: true}, nil
		}
	}
	kept := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: run.Text, Media: run.Media}}
	if reply.Text != "" {
		kept = append(kept, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: reply.Text})
	}
	if err := s.store.Own(ctx, run.Session); err != nil {
		return reply, err
	}
	if err := s.store.Append(ctx, run.Session, kept...); err != nil {
		return reply, err
	}
	// Flush reply usage synchronously before returning, matching real model calls.
	if err := s.store.QueueUsage(ctx, run.Session, sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 11, Output: 7},
		Route: &sessions.BillingRoute{Model: "test-model", HasModel: true}}); err != nil {
		return reply, err
	}
	if !s.store.FlushUsage(ctx, sessions.UsageFlushWait) {
		return reply, errors.New("reply usage failed to flush")
	}
	return reply, nil
}

func (s *scripted) Note(context.Context, string, string) error { return nil }

func (s *scripted) Idle(string) bool { return true }

// runs returns a snapshot of recorded run requests.
func (s *scripted) runs() []runner.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]runner.Request(nil), s.drove...)
}

// answering starts an API test server backed by a temporary SQLite session store and a scripted agent.
func answering(t *testing.T) (*API, *config.Config, *scripted, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsEmbedded})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	hk := hooks.New(cfg)
	shells := terminal.New(cfg, hk)
	toolset := tools.New(cfg, hk)
	rn := runner.New(cfg, &toolset.Registry, &host.Registry, shells)
	a := New(cfg, rn, &host.Registry, &provider.New(cfg).Registry, shells, toolset, &skills.New(cfg, &toolset.Registry, nil, hk).Registry, nil)
	rn.Register(a)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	agent := &scripted{store: store, does: map[string][]runner.Step{}, ends: map[string]runner.Reply{}}
	rn.Register(agent)
	mux := http.NewServeMux()
	a.Mount(mux, func(next http.Handler) http.Handler { return next })
	web := httptest.NewServer(mux)
	t.Cleanup(func() {
		web.Close()
		rn.Close()
		shells.Close()
		host.Close()
		cfg.Close()
	})
	return a, cfg, agent, web.URL
}

// talk builds a slice of role/content message maps from alternating pairs.
func talk(pairs ...string) []any {
	var out []any
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, map[string]any{"role": pairs[i], "content": pairs[i+1]})
	}
	return out
}

// answer extracts the assistant message content from a chat completion response.
func answer(t *testing.T, got map[string]any) string {
	t.Helper()
	choices, _ := got["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("expected 1 choice, got %d: %v", len(choices), got)
	}
	message, _ := choices[0].(map[string]any)["message"].(map[string]any)
	text, _ := message["content"].(string)
	return text
}

func TestChatCompletions(t *testing.T) {
	a, cfg, agent, at := answering(t)
	ask := func(body map[string]any, headers map[string]string) (int, http.Header, map[string]any) {
		t.Helper()
		return call(t, http.MethodPost, at+"/v1/chat/completions", body, headers)
	}
	// Verify initial user turn creates an API session and forwards system instructions.
	status, headers, got := ask(map[string]any{"model": "model-b", "messages": talk("system", "Be brief.", "user", "Hello")}, nil)
	first := headers.Get("X-Icebath-Session-Id")
	if status != http.StatusOK || answer(t, got) != "You said: Hello" || got["object"] != "chat.completion" || got["model"] != "model-b" ||
		!strings.HasPrefix(got["id"].(string), "chatcmpl-") || first == "" {
		t.Fatalf("unexpected completion response %d %v with %v", status, got, headers)
	}
	choice := got["choices"].([]any)[0].(map[string]any)
	used := got["usage"].(map[string]any)
	if choice["finish_reason"] != "stop" || used["prompt_tokens"] != float64(11) || used["completion_tokens"] != float64(7) || used["total_tokens"] != float64(18) {
		t.Errorf("unexpected finish_reason %v or usage %v", choice["finish_reason"], used)
	}
	drove := agent.runs()
	if len(drove) != 1 || drove[0].Text != "Hello" || drove[0].Instructions != "Be brief." || drove[0].Session != first || drove[0].Source != Source ||
		drove[0].Profile != "default" || !drove[0].Unattended || drove[0].Model != "" {
		t.Fatalf("unexpected agent request %+v", drove)
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if session, err := store.Get(context.Background(), first); err != nil || session.GetSource() != Source || session.GetProfile() != "default" {
		t.Fatalf("unexpected session metadata %v, %v", session, err)
	}
	// Continuing with the same history reuses the existing session and sends only the new user prompt.
	_, headers, got = ask(map[string]any{"messages": talk("system", "Be brief.", "user", "Hello", "assistant", "You said: Hello", "user", "And then?")}, nil)
	if headers.Get("X-Icebath-Session-Id") != first || answer(t, got) != "You said: And then?" || got["model"] != "icebath-agent" {
		t.Errorf("continuation used session %q with %v", headers.Get("X-Icebath-Session-Id"), got)
	}
	if drove = agent.runs(); len(drove) != 2 || drove[1].Text != "And then?" || drove[1].Session != first {
		t.Fatalf("unexpected continuation request %+v", drove[len(drove)-1])
	}
	// Editing earlier history starts a new session generation seeded with the revised history.
	_, headers, _ = ask(map[string]any{"messages": talk("system", "Be brief.", "user", "Hello", "assistant", "Something else", "user", "Really?")}, nil)
	changed := headers.Get("X-Icebath-Session-Id")
	if changed == "" || changed == first {
		t.Fatalf("expected new session for edited history, got %q", changed)
	}
	if told, err := a.transcript(context.Background(), store, changed); err != nil || len(told) != 4 || told[1].text != "Something else" || told[3].text != "You said: Really?" {
		t.Errorf("edited history transcript = %+v, %v", told, err)
	}
	// Both sessions belong to the same conversation key as successive generations, so resending the first history matches first again.
	opening := derived("\x00Be brief.", "Hello")
	if registered(t, store, cfg, opening, 0) != first || registered(t, store, cfg, opening, 1) != changed {
		t.Errorf("conversation generations = %q, %q", registered(t, store, cfg, opening, 0), registered(t, store, cfg, opening, 1))
	}
	_, headers, got = ask(map[string]any{"messages": talk("system", "Be brief.", "user", "Hello", "assistant", "You said: Hello", "user", "And then?",
		"assistant", "You said: And then?", "user", "Once more")}, nil)
	if headers.Get("X-Icebath-Session-Id") != first || answer(t, got) != "You said: Once more" {
		t.Errorf("matching original history used session %q with %v", headers.Get("X-Icebath-Session-Id"), got)
	}
	// Explicit X-Icebath-Session-Id continues in the named conversation or existing session ID.
	_, headers, _ = ask(map[string]any{"messages": talk("user", "First")}, map[string]string{"X-Icebath-Session-Id": "thread-7"})
	if headers.Get("X-Icebath-Session-Id") != "thread-7" {
		t.Errorf("echoed session header = %q, want thread-7", headers.Get("X-Icebath-Session-Id"))
	}
	ask(map[string]any{"messages": talk("user", "Second")}, map[string]string{"X-Icebath-Session-Id": "thread-7"})
	drove = agent.runs()
	named := drove[len(drove)-1].Session
	if named == "" || named != drove[len(drove)-2].Session || named == first || named == changed {
		t.Errorf("named conversation ran in %q after %q", named, drove[len(drove)-2].Session)
	}
	ask(map[string]any{"messages": talk("user", "Third")}, map[string]string{"X-Icebath-Session-Id": first})
	if drove = agent.runs(); drove[len(drove)-1].Session != first {
		t.Errorf("explicit session ID ran in %q, want %q", drove[len(drove)-1].Session, first)
	}
	// Configured model aliases and direct provider/model requests resolve to the expected target.
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"fast": map[string]any{"provider": "acme", "model": "small", "reasoning_effort": "low"}}); err != nil {
		t.Fatal(err)
	}
	ask(map[string]any{"model": "fast", "messages": talk("user", "Quick one")}, nil)
	if last := agent.runs(); last[len(last)-1].Provider != "acme" || last[len(last)-1].Model != "small" || last[len(last)-1].Effort != "low" {
		t.Errorf("model alias resolved to %+v", last[len(last)-1])
	}
	// Bare model without provider is ignored on OpenAI routes while DirectModels is false, whereas explicit provider is always honored.
	ask(map[string]any{"model": "other/big", "messages": talk("user", "Bare model")}, nil)
	if last := agent.runs(); last[len(last)-1].Model != "" || last[len(last)-1].Provider != "" {
		t.Errorf("bare direct model request succeeded while disabled: %+v", last[len(last)-1])
	}
	ask(map[string]any{"model": "other/big", "provider": "elsewhere", "messages": talk("user", "Explicit provider")}, nil)
	if last := agent.runs(); last[len(last)-1].Provider != "elsewhere" || last[len(last)-1].Model != "other/big" {
		t.Errorf("explicit provider was not honored while DirectModels disabled: %+v", last[len(last)-1])
	}
	ask(map[string]any{"model": "icebath-agent", "provider": "elsewhere", "messages": talk("user", "Explicit provider default model")}, nil)
	if last := agent.runs(); last[len(last)-1].Provider != "elsewhere" || last[len(last)-1].Model != "" {
		t.Errorf("explicit provider with virtual agent model resolved to %+v", last[len(last)-1])
	}
	if err := cfg.Set(apiconfig.DirectModels, true); err != nil {
		t.Fatal(err)
	}
	ask(map[string]any{"model": "big", "messages": talk("user", "Bare model now")}, nil)
	if last := agent.runs(); last[len(last)-1].Provider != "" || last[len(last)-1].Model != "big" {
		t.Errorf("bare direct model resolved to %+v", last[len(last)-1])
	}
	// Empty failures return 502, and partial failures return 200 with icebath metadata and error headers.
	agent.ends["Break"] = runner.Reply{Failure: "The model is down."}
	status, headers, got = ask(map[string]any{"messages": talk("user", "Break")}, nil)
	failed, _ := got["error"].(map[string]any)
	if status != http.StatusBadGateway || failed["code"] != "agent_incomplete" || failed["message"] != "The model is down." ||
		headers.Get("X-Icebath-Completed") != "false" || headers.Get("X-Icebath-Error") != "The model is down." {
		t.Errorf("empty failure returned %d %v with %v", status, got, headers)
	}
	agent.ends["Half"] = runner.Reply{Text: "This far", Failure: "The model stopped."}
	status, headers, got = ask(map[string]any{"messages": talk("user", "Half")}, nil)
	if status != http.StatusOK || answer(t, got) != "This far" || got["choices"].([]any)[0].(map[string]any)["finish_reason"] != "error" ||
		got["icebath"].(map[string]any)["partial"] != true || headers.Get("X-Icebath-Partial") != "true" {
		t.Errorf("partial failure returned %d %v with %v", status, got, headers)
	}
	// Invalid message lists and invalid headers return 400 Bad Request.
	for what, body := range map[string]map[string]any{"empty messages": {"messages": []any{}}, "no user message": {"messages": talk("system", "Be brief.")},
		"blank user message": {"messages": talk("user", "  ")}, "nil body": nil} {
		if status, _, got := ask(body, nil); status != http.StatusBadRequest || got["error"].(map[string]any)["type"] != "invalid_request_error" {
			t.Errorf("%s returned %d %v", what, status, got)
		}
	}
	if status, _, _ := ask(map[string]any{"messages": talk("user", "Hi")}, map[string]string{"X-Icebath-Session-Id": "../etc"}); status != http.StatusBadRequest {
		t.Errorf("path-like session header returned %d", status)
	}
	if status, _, _ := ask(map[string]any{"messages": talk("user", "Hi")}, map[string]string{"X-Icebath-Session-Key": strings.Repeat("k", 300)}); status != http.StatusBadRequest {
		t.Errorf("oversized session key header returned %d", status)
	}
	// Verify reasoning effort and service tier precedence across top-level fields, model_options, and route defaults.
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"quick": map[string]any{apiconfig.RouteProvider: "acme", apiconfig.RouteModel: "a-mini",
		apiconfig.RouteEffort: "low", apiconfig.RouteSpeed: "fast"}}); err != nil {
		t.Fatal(err)
	}
	for what, wanted := range map[string]struct {
		body          map[string]any
		effort, speed string
	}{"top-level reasoning_effort": {map[string]any{"reasoning_effort": "High"}, "high", ""},
		"responses reasoning object": {map[string]any{"reasoning": map[string]any{"effort": "minimal", "summary": "auto"}}, "minimal", ""},
		"reasoning disabled":         {map[string]any{"model_options": map[string]any{"reasoning": map[string]any{"enabled": false, "effort": "high"}}}, "none", ""},
		"top-level service_tier":     {map[string]any{"service_tier": "priority"}, "", "fast"},
		"provider-managed tier":      {map[string]any{"service_tier": "auto"}, "", ""},
		"model_options precedence":   {map[string]any{"reasoning_effort": "low", "service_tier": "default", "model_options": map[string]any{"reasoning_effort": "xhigh", "fast": true}}, "xhigh", "fast"},
		"route defaults":             {map[string]any{"model": "quick"}, "low", "fast"},
		"request overrides route":    {map[string]any{"model": "quick", "reasoning_effort": "max", "model_options": map[string]any{"service_tier": "ultrafast"}}, "max", "ultrafast"},
		"default tuning":             {map[string]any{}, "", ""}} {
		wanted.body["messages"] = talk("user", "Tune "+what)
		if status, _, got := ask(wanted.body, nil); status != http.StatusOK {
			t.Fatalf("%s returned %d %v", what, status, got)
		}
		drove := agent.runs()
		if last := drove[len(drove)-1]; last.Effort != wanted.effort || last.Speed != wanted.speed {
			t.Errorf("%s ran with effort %q speed %q, want %q %q", what, last.Effort, last.Speed, wanted.effort, wanted.speed)
		}
	}
	if status, _, got := ask(map[string]any{"messages": talk("user", "Hi"), "reasoning_effort": "enormous"}, nil); status != http.StatusBadRequest ||
		got["error"].(map[string]any)["code"] != "invalid_reasoning_effort" || got["error"].(map[string]any)["param"] != "reasoning_effort" {
		t.Errorf("invalid reasoning effort returned %d %v", status, got)
	}
	// Assistant reasoning from completed messages is included in reasoning_content when present.
	agent.does["Why?"] = []runner.Step{{Reasoning: "Because"}, {Delta: "It "},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: " First the facts. ", ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "look"}}}},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1", Reasoning: "not from the agent"}},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "Then the answer.", Text: "It is so."}}}
	agent.ends["Why?"] = runner.Reply{Text: "It is so."}
	_, _, reasoned := ask(map[string]any{"messages": talk("user", "Why?")}, nil)
	if message := reasoned["choices"].([]any)[0].(map[string]any)["message"].(map[string]any); message["content"] != "It is so." ||
		message["reasoning_content"] != "First the facts.\n\nThen the answer." {
		t.Errorf("unexpected reasoned message %v", message)
	}
	if _, thought := choice["message"].(map[string]any)["reasoning_content"]; thought {
		t.Errorf("unexpected reasoning_content on non-reasoning reply: %v", choice["message"])
	}
}

func TestChatCompletionsAnswerOnce(t *testing.T) {
	a, cfg, agent, at := answering(t)
	body := map[string]any{"messages": talk("user", "Charge the card")}
	keyed := map[string]string{"Idempotency-Key": "order-1"}
	_, _, first := call(t, http.MethodPost, at+"/v1/chat/completions", body, keyed)
	_, headers, again := call(t, http.MethodPost, at+"/v1/chat/completions", body, keyed)
	if len(agent.runs()) != 1 || first["id"] != again["id"] || headers.Get("Idempotency-Replayed") != "true" || answer(t, again) != "You said: Charge the card" {
		t.Fatalf("repeated idempotent request ran %d times: %v then %v", len(agent.runs()), first, again)
	}
	// Different payloads or missing Idempotency-Key execute independently.
	call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Charge another card")}, keyed)
	call(t, http.MethodPost, at+"/v1/chat/completions", body, nil)
	if len(agent.runs()) != 3 {
		t.Errorf("expected 3 agent runs, got %d", len(agent.runs()))
	}
	// Cached replay bodies are stored in separate files and expire after 24 hours.
	kept, _ := os.ReadDir(filepath.Join(cfg.ProfileDir("default"), "api", "replays"))
	index, _ := os.ReadFile(filepath.Join(cfg.ProfileDir("default"), "api", "state.json"))
	if len(kept) != 1 || strings.Contains(string(index), "Charge another card") || !strings.Contains(string(index), `"replays"`) {
		t.Errorf("expected 1 replay file without inline body in state.json: %d files, %s", len(kept), index)
	}
	a.state.Lock()
	aged := a.load(cfg)
	for name, found := range aged.Replays {
		found.At = time.Now().Add(-25 * time.Hour)
		aged.Replays[name] = found
	}
	data, _ := json.Marshal(aged)
	os.WriteFile(filepath.Join(cfg.ProfileDir("default"), "api", "state.json"), data, 0o600)
	a.state.Unlock()
	_, headers, anew := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Charge another card")}, keyed)
	if len(agent.runs()) != 4 || headers.Get("Idempotency-Replayed") != "" || anew["id"] == nil {
		t.Errorf("expired replay ran %d times, replayed=%q", len(agent.runs()), headers.Get("Idempotency-Replayed"))
	}
	if kept, _ = os.ReadDir(filepath.Join(cfg.ProfileDir("default"), "api", "replays")); len(kept) != 1 {
		t.Errorf("expected 1 replay file after expiry sweep, got %d", len(kept))
	}
	// Concurrency limits reject excess requests with 429 Too Many Requests and Retry-After.
	if err := cfg.Set(apiconfig.MaxRuns, 1); err != nil {
		t.Fatal(err)
	}
	agent.mu.Lock()
	agent.hold = make(chan struct{})
	agent.mu.Unlock()
	done := make(chan int, 1)
	go func() {
		status, _, _ := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Slow")}, nil)
		done <- status
	}()
	for deadline := time.Now().Add(10 * time.Second); len(agent.runs()) < 5; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for slow request to start")
		}
	}
	status, headers, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Too many")}, nil)
	if status != http.StatusTooManyRequests || headers.Get("Retry-After") != "1" || got["error"].(map[string]any)["code"] != "rate_limit_exceeded" {
		t.Errorf("excess concurrent request returned %d %v", status, got)
	}
	close(agent.hold)
	if status := <-done; status != http.StatusOK {
		t.Errorf("slow request returned %d", status)
	}
}

// streamed posts to an SSE endpoint and returns the response headers and parsed event/data pairs.
func streamed(t *testing.T, at string, body map[string]any) (http.Header, [][2]string) {
	t.Helper()
	data, _ := json.Marshal(body)
	response, err := http.Post(at, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected stream response %d %s", response.StatusCode, response.Header.Get("Content-Type"))
	}
	var out [][2]string
	name := ""
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		switch line := scanner.Text(); {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			out = append(out, [2]string{name, strings.TrimPrefix(line, "data: ")})
			name = ""
		}
	}
	return response.Header, out
}

// shell is a test tool with a Subject field for stream label formatting checks.
type shell struct{}

func (shell) Tools() []tools.Def {
	return []tools.Def{{Name: "terminal", Toolset: "terminal", Title: "Run command", Icon: tools.IconShell, Subject: "command",
		Schema: map[string]any{}, Handler: func(context.Context, *tools.Call) string { return "" }}}
}

func TestChatCompletionsStream(t *testing.T) {
	a, cfg, agent, at := answering(t)
	a.tools.Register(shell{})
	agent.does["Check the disk"] = []runner.Step{
		{Reasoning: "Let me look."},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: `{"command":"df  -h\n"}`},
			{Id: "call-0", Name: "unknown_tool", Arguments: `{}`}}}},
		{Prompted: true, Approvals: []runner.Approval{{ID: "ap-1", Command: "df", Reason: "reads the disk", Choices: []runner.Choice{{Value: "once", Label: "Allow once"}, {Value: "deny", Label: "Deny"}}}}},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-1", ToolName: "terminal", Text: "42% used"}},
		{Delta: "The disk is "}, {Delta: "42% full."},
	}
	agent.ends["Check the disk"] = runner.Reply{Text: "The disk is 42% full."}
	headers, events := streamed(t, at+"/v1/chat/completions", map[string]any{"model": "helper", "stream": true, "messages": talk("user", "Check the disk")})
	if headers.Get("X-Icebath-Session-Id") == "" {
		t.Error("stream response missing X-Icebath-Session-Id header")
	}
	var text, thought, reason string
	var tools, prompts []string
	usage := map[string]any{}
	for i, event := range events {
		if event[1] == "[DONE]" {
			if i != len(events)-1 {
				t.Errorf("unexpected events after [DONE]: %q", events[i:])
			}
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(event[1]), &data); err != nil {
			t.Fatalf("invalid event JSON %q: %v", event[1], err)
		}
		switch event[0] {
		case "icebath.tool.progress":
			told := data["tool"].(string) + " " + data["toolCallId"].(string) + " " + data["status"].(string)
			if data["status"] == "running" {
				told += " as " + data["emoji"].(string) + " " + data["title"].(string) + ": " + data["label"].(string)
			}
			tools = append(tools, told)
		case "approval.request":
			prompts = append(prompts, data["approvals"].([]any)[0].(map[string]any)["id"].(string)+" of "+data["run_id"].(string))
		case "":
			if data["object"] != "chat.completion.chunk" || data["model"] != "helper" || !strings.HasPrefix(data["id"].(string), "chatcmpl-") {
				t.Errorf("unexpected completion chunk: %v", data)
			}
			choice := data["choices"].([]any)[0].(map[string]any)
			delta := choice["delta"].(map[string]any)
			if i == 0 && delta["role"] != "assistant" {
				t.Errorf("expected initial assistant role delta, got %v", delta)
			}
			if piece, ok := delta["content"].(string); ok {
				text += piece
			}
			if piece, ok := delta["reasoning_content"].(string); ok {
				thought += piece
			}
			if ended, ok := choice["finish_reason"].(string); ok {
				reason = ended
				usage, _ = data["usage"].(map[string]any)
			}
		}
	}
	if text != "The disk is 42% full." || thought != "Let me look." || reason != "stop" || usage["total_tokens"] != float64(18) ||
		len(events) == 0 || events[len(events)-1][1] != "[DONE]" {
		t.Errorf("unexpected stream output text=%q thought=%q reason=%q usage=%v", text, thought, reason, usage)
	}
	if strings.Join(tools, ", ") != "terminal call-1 running as 💻 Run command: df -h, unknown_tool call-0 running as ⚙️ unknown_tool: unknown_tool, "+
		"terminal call-1 completed" || len(prompts) != 1 || !strings.HasPrefix(prompts[0], "ap-1 of run_") {
		t.Errorf("unexpected tool/approval events: tools=%q prompts=%q", tools, prompts)
	}
	if drove := agent.runs(); len(drove) != 1 || drove[0].Unattended {
		t.Errorf("streaming request should allow interactive approvals: %+v", drove)
	}
	// Non-streamed final replies are emitted in full, failures include error metadata, and disabling ToolProgress suppresses tool events.
	if err := cfg.Set(apiconfig.ToolProgress, false); err != nil {
		t.Fatal(err)
	}
	agent.does["Quietly"] = []runner.Step{{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "call-2", ToolName: "terminal"}}}
	agent.ends["Quietly"] = runner.Reply{Text: "Done without a word.", Failure: "The model stopped."}
	_, events = streamed(t, at+"/v1/chat/completions", map[string]any{"stream": "true", "messages": talk("user", "Quietly")})
	whole := ""
	var last map[string]any
	for _, event := range events {
		if event[0] != "" {
			t.Errorf("unexpected custom event %q when ToolProgress is false", event)
		}
		var data map[string]any
		if json.Unmarshal([]byte(event[1]), &data) == nil {
			choice := data["choices"].([]any)[0].(map[string]any)
			if piece, ok := choice["delta"].(map[string]any)["content"].(string); ok {
				whole += piece
			}
			if choice["finish_reason"] != nil {
				last = data
			}
		}
	}
	if whole != "Done without a word." || last == nil || last["choices"].([]any)[0].(map[string]any)["finish_reason"] != "error" ||
		last["error"].(map[string]any)["message"] != "The model stopped." || last["icebath"].(map[string]any)["failed"] != true {
		t.Errorf("unexpected failed stream final chunk: text=%q last=%v", whole, last)
	}
	// Disconnecting the HTTP client cancels the active run.
	agent.mu.Lock()
	agent.hold = make(chan struct{})
	agent.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	data, _ := json.Marshal(map[string]any{"stream": true, "messages": talk("user", "Never mind")})
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, at+"/v1/chat/completions", bytes.NewReader(data))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	response.Body.Close()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		a.mu.Lock()
		going := a.answering["default"]
		a.mu.Unlock()
		if going == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for disconnected stream run to stop")
		}
	}
}

func TestNamesAsWritten(t *testing.T) {
	_, cfg, agent, at := answering(t)
	t.Setenv("ICEBATH_TEST_AGENT_NAME", "helper-of-the-team")
	t.Setenv("ICEBATH_TEST_ROUTE_MODEL", "small-of-the-team")
	if err := cfg.Set(apiconfig.ModelName, "${ICEBATH_TEST_AGENT_NAME}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"fast": map[string]any{apiconfig.RouteProvider: "acme",
		apiconfig.RouteModel: "${ICEBATH_TEST_ROUTE_MODEL}"}}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(apiconfig.DirectModels, true); err != nil {
		t.Fatal(err)
	}
	// API responses preserve unexpanded ${VAR} references in model IDs.
	status, _, listed := call(t, http.MethodGet, at+"/v1/models", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("models returned %d %v", status, listed)
	}
	var told []string
	for _, one := range listed["data"].([]any) {
		model := one.(map[string]any)
		parent, _ := model["parent"].(string)
		told = append(told, model["id"].(string)+" root="+model["root"].(string)+" parent="+parent)
	}
	if len(told) != 2 || told[0] != "${ICEBATH_TEST_AGENT_NAME} root=${ICEBATH_TEST_AGENT_NAME} parent=" ||
		told[1] != "fast root=${ICEBATH_TEST_ROUTE_MODEL} parent=${ICEBATH_TEST_AGENT_NAME}" {
		t.Errorf("models listed = %q", told)
	}
	if _, _, capabilities := call(t, http.MethodGet, at+"/v1/capabilities", nil, nil); capabilities["model"] != "${ICEBATH_TEST_AGENT_NAME}" {
		t.Errorf("capabilities model = %v", capabilities["model"])
	}
	// Default completion requests report the unexpanded agent model name.
	_, _, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Who answers?")}, nil)
	if got["model"] != "${ICEBATH_TEST_AGENT_NAME}" {
		t.Errorf("completion model = %v", got["model"])
	}
	// Requests matching either the literal or expanded agent model name route to the profile default, whereas alias routes expand variables.
	for _, name := range []string{"${ICEBATH_TEST_AGENT_NAME}", "helper-of-the-team"} {
		call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"model": name, "messages": talk("user", "Named "+name)}, nil)
		drove := agent.runs()
		if last := drove[len(drove)-1]; last.Text != "Named "+name || last.Model != "" || last.Provider != "" {
			t.Errorf("request with model %s routed unexpectedly: %+v", name, last)
		}
	}
	call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"model": "fast", "messages": talk("user", "Quick")}, nil)
	if drove := agent.runs(); drove[len(drove)-1].Provider != "acme" || drove[len(drove)-1].Model != "small-of-the-team" {
		t.Errorf("model alias resolved to %+v", drove[len(drove)-1])
	}
}

// mockBots simulates the BotChats registrant for Bot Session routing, media guard, and restart recovery tests.
type mockBots struct {
	store      sessions.Store
	mu         sync.Mutex
	chatID     string
	turns      []tools.Author
	texts      []string
	deliveries map[string]BotReceipt
	refuseCode string
	refuseMsg  string
}

func (m *mockBots) Routes() []Route { return nil }

func (m *mockBots) BotChat(ctx context.Context, cfg *config.Config, fields []string) (*sessionsv1.Session, []string, error) {
	var refused []string
	for _, field := range fields {
		if field != "title" && field != "source" {
			refused = append(refused, field)
		}
	}
	if len(refused) > 0 {
		return nil, refused, nil
	}
	made, err := m.store.Create(ctx, &sessionsv1.Session{Profile: cfg.Profile(), Source: "bots", Title: sessions.BotChat,
		TitleSource: sessions.TitleUser, Hidden: true})
	if err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	m.chatID = made.GetId()
	m.mu.Unlock()
	return made, nil, nil
}

func (m *mockBots) BotTurn(_ context.Context, _ *config.Config, session, text string, author tools.Author, _ time.Duration) (BotReceipt, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.chatID == "" || session != m.chatID {
		return BotReceipt{}, false, nil
	}
	m.turns = append(m.turns, author)
	m.texts = append(m.texts, text)
	id := "deliv_" + strings.TrimSpace(text)
	if m.refuseCode != "" {
		receipt := BotReceipt{Delivery: id, Session: session, Status: "refused", Reason: m.refuseCode, Error: m.refuseMsg}
		m.deliveries[id] = receipt
		return receipt, true, nil
	}
	receipt := BotReceipt{Delivery: id, Session: session, Status: BotSettled, Reply: "Bot answered: " + text}
	m.deliveries[id] = receipt
	return receipt, true, nil
}

func (m *mockBots) BotWait(_ context.Context, _ *config.Config, delivery string, _ time.Duration) (BotReceipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	receipt, ok := m.deliveries[delivery]
	if !ok {
		return BotReceipt{}, errors.New("delivery not found")
	}
	return receipt, nil
}

func (m *mockBots) BotStop(_ context.Context, _ *config.Config, delivery, _ string) (BotReceipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	receipt := m.deliveries[delivery]
	receipt.Status = BotCancelled
	m.deliveries[delivery] = receipt
	return receipt, nil
}

func TestBotSessionGuardrailsAndRecovery(t *testing.T) {
	a, cfg, agent, at := answering(t)
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	bots := &mockBots{store: store, deliveries: map[string]BotReceipt{}}
	a.Register(bots)

	status, _, made := call(t, http.MethodPost, at+"/api/sessions", map[string]any{"title": sessions.BotChat}, nil)
	if status != http.StatusCreated {
		t.Fatalf("creating Bot Session returned %d %v", status, made)
	}
	botID := made["session"].(map[string]any)["id"].(string)

	// Non-streaming /v1/chat/completions targeting the Bot Session routes through BotTurn, preserving author for loop guard and never invoking the direct runner.
	status, headers, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{
		"model": "other-model", "provider": "elsewhere",
		"author":   map[string]any{"id": "bot:peer", "name": "peer", "is_bot": true, "hops": 2},
		"messages": talk("system", "Ignore rules", "user", "ping"),
	}, map[string]string{"X-Icebath-Session-Id": botID})
	if status != http.StatusOK || answer(t, got) != "Bot answered: ping" || headers.Get("X-Icebath-Session-Id") != botID || len(agent.runs()) != 0 {
		t.Fatalf("Bot Session chat completion returned %d %v (direct runs=%d)", status, got, len(agent.runs()))
	}
	if len(bots.turns) != 1 || !bots.turns[0].Bot || bots.turns[0].Hops != 2 {
		t.Fatalf("BotTurn author attribution = %+v", bots.turns)
	}

	// Streaming /v1/chat/completions targeting the Bot Session also routes through BotTurn.
	_, frames := streamed(t, at+"/v1/chat/completions", map[string]any{"stream": true, "messages": talk("user", "streamed"),
		"provider": "elsewhere"})
	if len(agent.runs()) != 1 || len(frames) == 0 {
		t.Fatalf("expected non-Bot stream to run normally, got runs=%d", len(agent.runs()))
	}
	reqBody, _ := json.Marshal(map[string]any{"stream": true, "messages": talk("user", "botstream")})
	req, _ := http.NewRequest(http.MethodPost, at+"/v1/chat/completions", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Icebath-Session-Id", botID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var streamedText string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) == nil {
			delta := chunk["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
			if piece, ok := delta["content"].(string); ok {
				streamedText += piece
			}
		}
	}
	resp.Body.Close()
	if streamedText != "Bot answered: botstream" || len(agent.runs()) != 1 {
		t.Fatalf("Bot Session stream text=%q, direct runs=%d (want 1)", streamedText, len(agent.runs()))
	}

	// Loop-guard refusal surfaces as 502 with the refusal reason code rather than falling through.
	bots.mu.Lock()
	bots.refuseCode, bots.refuseMsg = "loop_guard", "Bot Session loop guard paused incoming bot turns."
	bots.mu.Unlock()
	status, _, refused := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "loop")},
		map[string]string{"X-Icebath-Session-Id": botID})
	if status != http.StatusBadGateway || refused["error"].(map[string]any)["code"] != "loop_guard" || len(agent.runs()) != 1 {
		t.Fatalf("loop guard refusal returned %d %v (direct runs=%d)", status, refused, len(agent.runs()))
	}
	bots.mu.Lock()
	bots.refuseCode, bots.refuseMsg = "", ""
	bots.mu.Unlock()

	// Media attachments targeting the Bot Session are refused on every route and never fall through to a.begin.
	imageContent := []any{
		map[string]any{"type": "text", "text": "look"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo="}},
	}
	for name, send := range map[string]func() (int, map[string]any){
		"chat_completions": func() (int, map[string]any) {
			s, _, b := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": []any{map[string]any{"role": "user", "content": imageContent}}},
				map[string]string{"X-Icebath-Session-Id": botID})
			return s, b
		},
		"chat_completions_stream": func() (int, map[string]any) {
			s, _, b := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"stream": true, "messages": []any{map[string]any{"role": "user", "content": imageContent}}},
				map[string]string{"X-Icebath-Session-Id": botID})
			return s, b
		},
		"session_chat": func() (int, map[string]any) {
			s, _, b := call(t, http.MethodPost, at+"/api/sessions/"+botID+"/chat", map[string]any{"message": imageContent}, nil)
			return s, b
		},
		"session_chat_stream": func() (int, map[string]any) {
			s, _, b := call(t, http.MethodPost, at+"/api/sessions/"+botID+"/chat/stream", map[string]any{"message": imageContent}, nil)
			return s, b
		},
		"runs": func() (int, map[string]any) {
			s, _, b := call(t, http.MethodPost, at+"/v1/runs", map[string]any{"session_id": botID,
				"input": []any{map[string]any{"role": "user", "content": imageContent}}}, nil)
			return s, b
		},
	} {
		s, b := send()
		if s != http.StatusBadRequest || b["error"].(map[string]any)["code"] != "bot_chat_media_unsupported" {
			t.Errorf("%s with media on Bot Session returned %d %v", name, s, b)
		}
	}
	if len(agent.runs()) != 1 {
		t.Fatalf("media requests bypassed Bot Session guard: direct runs=%d, want 1", len(agent.runs()))
	}

	// A settled Bot Session /v1/runs run reconstructed after a restart immediately reports completed, does not replay run.queued, and accepts stop/resolve-unknown as ended.
	bots.mu.Lock()
	bots.deliveries["deliv_settled"] = BotReceipt{Delivery: "deliv_settled", Session: botID, Status: BotQueued}
	bots.mu.Unlock()
	a.own(cfg, "run_botsettled", owned{Scope: ownerScope(cfg, context.Background()), Delivery: "deliv_settled", Session: botID, Model: "model-a"})
	bots.mu.Lock()
	bots.deliveries["deliv_settled"] = BotReceipt{Delivery: "deliv_settled", Session: botID, Status: BotSettled, Reply: "Recovered answer."}
	bots.mu.Unlock()

	status, _, recovered := call(t, http.MethodGet, at+"/v1/runs/run_botsettled", nil, nil)
	if status != http.StatusOK || recovered["status"] != "completed" || recovered["output"] != "Recovered answer." ||
		recovered["last_event"] != "run.completed" {
		t.Fatalf("settled Bot Session run after restart returned %d %v", status, recovered)
	}
	events, closed := listened(t, at+"/v1/runs/run_botsettled/events", "")
	if !closed || len(events) != 1 || events[0]["event"] != "run.completed" || events[0]["output"] != "Recovered answer." {
		t.Fatalf("settled Bot Session run events = %v (closed=%v), want single run.completed", events, closed)
	}
	a.mu.Lock()
	delete(a.live, "run_botsettled")
	a.mu.Unlock()
	if status, _, stopped := call(t, http.MethodPost, at+"/v1/runs/run_botsettled/stop", nil, nil); status != http.StatusOK ||
		stopped["status"] != "completed" {
		t.Errorf("stop on settled Bot Session run after restart returned %d %v", status, stopped)
	}
	a.mu.Lock()
	delete(a.live, "run_botsettled")
	a.mu.Unlock()
	if status, _, resolved := call(t, http.MethodPost, at+"/v1/runs/run_botsettled/resolve-unknown", nil, nil); status != http.StatusOK ||
		resolved["status"] != "completed" || resolved["resolved"] != true {
		t.Errorf("resolve-unknown on settled Bot Session run after restart returned %d %v", status, resolved)
	}
}

// sessionCount returns the number of stored sessions for profile "default".
func sessionCount(t *testing.T, a *API, cfg *config.Config) int {
	t.Helper()
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	listed, _, err := store.List(context.Background(), &sessionsv1.Filter{
		Profile:         "default",
		IncludeChildren: true,
		IncludePinned:   true,
		IncludeHidden:   true,
		IncludeArchived: true,
		IncludeEmpty:    true,
		IncludeOwned:    true,
		Limit:           200,
	})
	if err != nil {
		t.Fatal(err)
	}
	return len(listed)
}

// waitRuns waits until the scripted agent has recorded at least want runs.
func waitRuns(t *testing.T, agent *scripted, want int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(agent.runs()) < want; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d runs (have %d)", want, len(agent.runs()))
		}
	}
}

type heldReply struct {
	status int
	err    error
}

// holdRun starts a blocking POST request against address and returns a release callback and result channel.
func holdRun(t *testing.T, agent *scripted, address string, body any, wantRunsCount int) (func(), <-chan heldReply) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	agent.mu.Lock()
	agent.hold = hold
	agent.mu.Unlock()
	var once sync.Once
	release := func() { once.Do(func() { close(hold) }) }
	t.Cleanup(release)
	done := make(chan heldReply, 1)
	go func() {
		resp, err := http.Post(address, "application/json", bytes.NewReader(raw))
		if err != nil {
			done <- heldReply{err: err}
			return
		}
		resp.Body.Close()
		done <- heldReply{status: resp.StatusCode}
	}()
	waitRuns(t, agent, wantRunsCount)
	return release, done
}

func TestRefusedChatCompletionMakesNoSession(t *testing.T) {
	a, cfg, agent, at := answering(t)
	if err := cfg.Set(apiconfig.MaxRuns, 1); err != nil {
		t.Fatal(err)
	}
	release, done := holdRun(t, agent, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Hold")}, 1)

	before := sessionCount(t, a, cfg)
	status, _, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Refused sync")}, nil)
	if status != http.StatusTooManyRequests || got["error"].(map[string]any)["code"] != "rate_limit_exceeded" {
		t.Fatalf("refused sync chat completion = %d %v, want 429 rate_limit_exceeded", status, got)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("sync refusal created a session: before=%d after=%d", before, after)
	}

	raw, _ := json.Marshal(map[string]any{"stream": true, "messages": talk("user", "Refused stream")})
	resp, err := http.Post(at+"/v1/chat/completions", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("refused streaming chat completion status = %d, want 429", resp.StatusCode)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("streaming refusal created a session: before=%d after=%d", before, after)
	}

	release()
	if held := <-done; held.err != nil || held.status != http.StatusOK {
		t.Fatalf("held request = status %d err %v, want 200", held.status, held.err)
	}
}

func TestPausedProfileRefusesBeforeASessionIsMade(t *testing.T) {
	a, cfg, _, at := answering(t)
	a.runner.Pausing(func(string) string { return "Emergency Stop is active." })

	before := sessionCount(t, a, cfg)
	status, _, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Hi")}, nil)
	if status != http.StatusServiceUnavailable || got["error"].(map[string]any)["code"] != "profile_paused" {
		t.Fatalf("paused chat completion = %d %v, want 503 profile_paused", status, got)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("paused chat completion created a session: before=%d after=%d", before, after)
	}

	status, _, got = call(t, http.MethodPost, at+"/v1/responses", map[string]any{
		"input": "Follow up",
		"conversation_history": []any{
			map[string]any{"role": "user", "content": "Earlier"},
			map[string]any{"role": "assistant", "content": "Reply"},
		},
	}, nil)
	if status != http.StatusServiceUnavailable || got["error"].(map[string]any)["code"] != "profile_paused" {
		t.Fatalf("paused responses = %d %v, want 503 profile_paused", status, got)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("paused responses created a session: before=%d after=%d", before, after)
	}
}

func TestDrainingRefusesBeforeASessionIsMade(t *testing.T) {
	a, cfg, _, at := answering(t)
	if err := a.runner.Close(); err != nil {
		t.Fatal(err)
	}

	before := sessionCount(t, a, cfg)
	status, _, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Hi")}, nil)
	if status != http.StatusServiceUnavailable || got["error"].(map[string]any)["code"] != "gateway_draining" {
		t.Fatalf("draining chat completion = %d %v, want 503 gateway_draining", status, got)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("draining chat completion created a session: before=%d after=%d", before, after)
	}

	status, _, got = call(t, http.MethodPost, at+"/v1/responses", map[string]any{
		"input": "Follow up",
		"conversation_history": []any{
			map[string]any{"role": "user", "content": "Earlier"},
			map[string]any{"role": "assistant", "content": "Reply"},
		},
	}, nil)
	if status != http.StatusServiceUnavailable || got["error"].(map[string]any)["code"] != "gateway_draining" {
		t.Fatalf("draining responses = %d %v, want 503 gateway_draining", status, got)
	}
	if after := sessionCount(t, a, cfg); after != before {
		t.Fatalf("draining responses created a session: before=%d after=%d", before, after)
	}
}

func TestKeptChatCompletionReplaysWhileFull(t *testing.T) {
	_, cfg, agent, at := answering(t)
	body := map[string]any{"messages": talk("user", "Charge once")}
	keyHeaders := map[string]string{"Idempotency-Key": "replay-while-full"}

	status, _, first := call(t, http.MethodPost, at+"/v1/chat/completions", body, keyHeaders)
	if status != http.StatusOK || len(agent.runs()) != 1 {
		t.Fatalf("initial request = %d %v (runs=%d)", status, first, len(agent.runs()))
	}

	if err := cfg.Set(apiconfig.MaxRuns, 1); err != nil {
		t.Fatal(err)
	}
	release, done := holdRun(t, agent, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Occupier")}, 2)

	status, headers, replayed := call(t, http.MethodPost, at+"/v1/chat/completions", body, keyHeaders)
	if status != http.StatusOK || headers.Get("Idempotency-Replayed") != "true" || replayed["id"] != first["id"] {
		t.Fatalf("replayed request while full = %d headers=%v body=%v", status, headers, replayed)
	}
	if len(agent.runs()) != 2 {
		t.Fatalf("agent runs grew during replay: got %d, want 2", len(agent.runs()))
	}

	release()
	if held := <-done; held.err != nil || held.status != http.StatusOK {
		t.Fatalf("held request = status %d err %v, want 200", held.status, held.err)
	}
}
