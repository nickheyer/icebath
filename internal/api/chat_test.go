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

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// An agent of the test's own: it answers each message with what the test has it say, keeps the message and the answer in the session
// as the agent does, and tells what follows the run what the test has it do on the way
type scripted struct {
	store sessions.Store
	mu    sync.Mutex
	// The runs it drove
	drove []runner.Request
	// What it does on the way to the answer to a text, and how the run of a text ends. An echo of the text for a text none is set for
	does map[string][]runner.Step
	ends map[string]runner.Reply
	// Held runs wait here until the test lets them go or they are stopped, before they do anything. Lingering ones wait here after
	// they did what they do on the way, before they answer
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
	// The reply's usage goes through the store's usage writer as a model call's does, and lands before the run returns
	if err := s.store.QueueUsage(ctx, run.Session, sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: 11, Output: 7},
		Route: &sessions.BillingRoute{Model: "test-model", HasModel: true}}); err != nil {
		return reply, err
	}
	if !s.store.FlushUsage(ctx, sessions.UsageFlushWait) {
		return reply, errors.New("the usage of the reply did not land")
	}
	return reply, nil
}

func (s *scripted) Note(context.Context, string, string) error { return nil }

func (s *scripted) Idle(string) bool { return true }

// The runs driven so far
func (s *scripted) runs() []runner.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]runner.Request(nil), s.drove...)
}

// The API over a session store and a host of runs of the test's own, answered by the test's agent
func answering(t *testing.T) (*API, *config.Config, *scripted, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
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

// A conversation as a program sends it: each pair is who wrote and what
func talk(pairs ...string) []any {
	var out []any
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, map[string]any{"role": pairs[i], "content": pairs[i+1]})
	}
	return out
}

// The text a chat completion answered with
func answer(t *testing.T, got map[string]any) string {
	t.Helper()
	choices, _ := got["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("the answer has %d choices: %v", len(choices), got)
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
	// The agent answers the last message of the user, told what the system messages say, in a session of the API
	status, headers, got := ask(map[string]any{"model": "model-b", "messages": talk("system", "Be brief.", "user", "Hello")}, nil)
	first := headers.Get("X-Icebath-Session-Id")
	if status != http.StatusOK || answer(t, got) != "You said: Hello" || got["object"] != "chat.completion" || got["model"] != "model-b" ||
		!strings.HasPrefix(got["id"].(string), "chatcmpl-") || first == "" {
		t.Fatalf("the answer is %d %v with %v", status, got, headers)
	}
	choice := got["choices"].([]any)[0].(map[string]any)
	used := got["usage"].(map[string]any)
	if choice["finish_reason"] != "stop" || used["prompt_tokens"] != float64(11) || used["completion_tokens"] != float64(7) || used["total_tokens"] != float64(18) {
		t.Errorf("the answer ended as %v and used %v", choice["finish_reason"], used)
	}
	drove := agent.runs()
	if len(drove) != 1 || drove[0].Text != "Hello" || drove[0].Instructions != "Be brief." || drove[0].Session != first || drove[0].Source != Source ||
		drove[0].Profile != "default" || !drove[0].Unattended || drove[0].Model != "" {
		t.Fatalf("the agent was asked %+v", drove)
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if session, err := store.Get(context.Background(), first); err != nil || session.GetSource() != Source || session.GetProfile() != "default" {
		t.Fatalf("the session of the conversation is %v, %v", session, err)
	}
	// A conversation sent again with one more message goes on in its session, and only the new message is sent to the agent
	_, headers, got = ask(map[string]any{"messages": talk("system", "Be brief.", "user", "Hello", "assistant", "You said: Hello", "user", "And then?")}, nil)
	if headers.Get("X-Icebath-Session-Id") != first || answer(t, got) != "You said: And then?" || got["model"] != "icebath-agent" {
		t.Errorf("the conversation went on in %q with %v", headers.Get("X-Icebath-Session-Id"), got)
	}
	if drove = agent.runs(); len(drove) != 2 || drove[1].Text != "And then?" || drove[1].Session != first {
		t.Fatalf("the agent was asked %+v", drove[len(drove)-1])
	}
	// One whose earlier messages a program changed goes on in a session that holds what the program tells
	_, headers, _ = ask(map[string]any{"messages": talk("system", "Be brief.", "user", "Hello", "assistant", "Something else", "user", "Really?")}, nil)
	changed := headers.Get("X-Icebath-Session-Id")
	if changed == "" || changed == first {
		t.Fatalf("a changed conversation went on in %q", changed)
	}
	if told, err := a.transcript(context.Background(), store, changed); err != nil || len(told) != 4 || told[1].text != "Something else" || told[3].text != "You said: Really?" {
		t.Errorf("the session of the changed conversation holds %+v, %v", told, err)
	}
	// The store keeps both as generations of the conversation's key, and a program that tells the first conversation whole again goes on
	// in its session
	opening := derived("\x00Be brief.", "Hello")
	if registered(t, store, cfg, opening, 0) != first || registered(t, store, cfg, opening, 1) != changed {
		t.Errorf("the generations of the conversation are %q and %q", registered(t, store, cfg, opening, 0), registered(t, store, cfg, opening, 1))
	}
	_, headers, got = ask(map[string]any{"messages": talk("system", "Be brief.", "user", "Hello", "assistant", "You said: Hello", "user", "And then?",
		"assistant", "You said: And then?", "user", "Once more")}, nil)
	if headers.Get("X-Icebath-Session-Id") != first || answer(t, got) != "You said: Once more" {
		t.Errorf("the first conversation told whole again went on in %q with %v", headers.Get("X-Icebath-Session-Id"), got)
	}
	// A program that names its conversation goes on where the name led before, whatever it tells of what was said, and one that names
	// a session of the profile goes on in that session
	_, headers, _ = ask(map[string]any{"messages": talk("user", "First")}, map[string]string{"X-Icebath-Session-Id": "thread-7"})
	if headers.Get("X-Icebath-Session-Id") != "thread-7" {
		t.Errorf("a named conversation is told back as %q", headers.Get("X-Icebath-Session-Id"))
	}
	ask(map[string]any{"messages": talk("user", "Second")}, map[string]string{"X-Icebath-Session-Id": "thread-7"})
	drove = agent.runs()
	named := drove[len(drove)-1].Session
	if named == "" || named != drove[len(drove)-2].Session || named == first || named == changed {
		t.Errorf("a named conversation went on in %q after %q", named, drove[len(drove)-2].Session)
	}
	ask(map[string]any{"messages": talk("user", "Third")}, map[string]string{"X-Icebath-Session-Id": first})
	if drove = agent.runs(); drove[len(drove)-1].Session != first {
		t.Errorf("a session named by its id was answered in %q", drove[len(drove)-1].Session)
	}
	// Names of the profile's own are answered by the models set for them, and any model where the profile lets programs name them
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"fast": map[string]any{"provider": "acme", "model": "small", "reasoning_effort": "low"}}); err != nil {
		t.Fatal(err)
	}
	ask(map[string]any{"model": "fast", "messages": talk("user", "Quick one")}, nil)
	if last := agent.runs(); last[len(last)-1].Provider != "acme" || last[len(last)-1].Model != "small" || last[len(last)-1].Effort != "low" {
		t.Errorf("a name of the profile's own was answered by %+v", last[len(last)-1])
	}
	ask(map[string]any{"model": "other/big", "provider": "elsewhere", "messages": talk("user", "Any model")}, nil)
	if last := agent.runs(); last[len(last)-1].Model != "" {
		t.Errorf("a program named a model the profile did not let it name: %+v", last[len(last)-1])
	}
	if err := cfg.Set(apiconfig.DirectModels, true); err != nil {
		t.Fatal(err)
	}
	ask(map[string]any{"model": "big", "provider": "elsewhere", "messages": talk("user", "Any model now")}, nil)
	if last := agent.runs(); last[len(last)-1].Provider != "elsewhere" || last[len(last)-1].Model != "big" {
		t.Errorf("a named model was answered by %+v", last[len(last)-1])
	}
	// A reply that failed with nothing written is a failure of the server, and one that failed after writing says so beside what it wrote
	agent.ends["Break"] = runner.Reply{Failure: "The model is down."}
	status, headers, got = ask(map[string]any{"messages": talk("user", "Break")}, nil)
	failed, _ := got["error"].(map[string]any)
	if status != http.StatusBadGateway || failed["code"] != "agent_incomplete" || failed["message"] != "The model is down." ||
		headers.Get("X-Icebath-Completed") != "false" || headers.Get("X-Icebath-Error") != "The model is down." {
		t.Errorf("a failed reply gave %d %v with %v", status, got, headers)
	}
	agent.ends["Half"] = runner.Reply{Text: "This far", Failure: "The model stopped."}
	status, headers, got = ask(map[string]any{"messages": talk("user", "Half")}, nil)
	if status != http.StatusOK || answer(t, got) != "This far" || got["choices"].([]any)[0].(map[string]any)["finish_reason"] != "error" ||
		got["icebath"].(map[string]any)["partial"] != true || headers.Get("X-Icebath-Partial") != "true" {
		t.Errorf("a reply that failed half way gave %d %v with %v", status, got, headers)
	}
	// What makes no conversation is refused
	for what, body := range map[string]map[string]any{"no messages": {"messages": []any{}}, "nothing of the user": {"messages": talk("system", "Be brief.")},
		"a message that says nothing": {"messages": talk("user", "  ")}, "no body": nil} {
		if status, _, got := ask(body, nil); status != http.StatusBadRequest || got["error"].(map[string]any)["type"] != "invalid_request_error" {
			t.Errorf("%s gave %d %v", what, status, got)
		}
	}
	if status, _, _ := ask(map[string]any{"messages": talk("user", "Hi")}, map[string]string{"X-Icebath-Session-Id": "../etc"}); status != http.StatusBadRequest {
		t.Errorf("a session named like a path gave %d", status)
	}
	if status, _, _ := ask(map[string]any{"messages": talk("user", "Hi")}, map[string]string{"X-Icebath-Session-Key": strings.Repeat("k", 300)}); status != http.StatusBadRequest {
		t.Errorf("a key too long gave %d", status)
	}
	// A request says how hard the model thinks and how fast it answers the way the OpenAI API has it said, or under model_options, which
	// counts over the rest. A name of the profile's own says it too, for a request that does not
	if err := cfg.Set(apiconfig.ModelRoutes, map[string]any{"quick": map[string]any{apiconfig.RouteProvider: "acme", apiconfig.RouteModel: "a-mini",
		apiconfig.RouteEffort: "low", apiconfig.RouteSpeed: "fast"}}); err != nil {
		t.Fatal(err)
	}
	for what, wanted := range map[string]struct {
		body          map[string]any
		effort, speed string
	}{"the effort of a chat completion": {map[string]any{"reasoning_effort": "High"}, "high", ""},
		"the effort of a response":         {map[string]any{"reasoning": map[string]any{"effort": "minimal", "summary": "auto"}}, "minimal", ""},
		"reasoning turned off":             {map[string]any{"model_options": map[string]any{"reasoning": map[string]any{"enabled": false, "effort": "high"}}}, "none", ""},
		"the tier of the OpenAI API":       {map[string]any{"service_tier": "priority"}, "", "fast"},
		"a tier left to the provider":      {map[string]any{"service_tier": "auto"}, "", ""},
		"model options over the rest":      {map[string]any{"reasoning_effort": "low", "service_tier": "default", "model_options": map[string]any{"reasoning_effort": "xhigh", "fast": true}}, "xhigh", "fast"},
		"what a name of the profile says":  {map[string]any{"model": "quick"}, "low", "fast"},
		"a request over the name it asks":  {map[string]any{"model": "quick", "reasoning_effort": "max", "model_options": map[string]any{"service_tier": "ultrafast"}}, "max", "ultrafast"},
		"a request that says nothing more": {map[string]any{}, "", ""}} {
		wanted.body["messages"] = talk("user", "Tune "+what)
		if status, _, got := ask(wanted.body, nil); status != http.StatusOK {
			t.Fatalf("%s gave %d %v", what, status, got)
		}
		drove := agent.runs()
		if last := drove[len(drove)-1]; last.Effort != wanted.effort || last.Speed != wanted.speed {
			t.Errorf("%s was run with effort %q and speed %q, want %q and %q", what, last.Effort, last.Speed, wanted.effort, wanted.speed)
		}
	}
	if status, _, got := ask(map[string]any{"messages": talk("user", "Hi"), "reasoning_effort": "enormous"}, nil); status != http.StatusBadRequest ||
		got["error"].(map[string]any)["code"] != "invalid_reasoning_effort" || got["error"].(map[string]any)["param"] != "reasoning_effort" {
		t.Errorf("an effort nobody may choose gave %d %v", status, got)
	}
	// What the agent reasoned on the way is told with a whole answer, and nothing of it with an answer that came with none
	agent.does["Why?"] = []runner.Step{{Reasoning: "Because"}, {Delta: "It "},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: " First the facts. ", ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "look"}}}},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c1", Reasoning: "not the agent's"}},
		{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Reasoning: "Then the answer.", Text: "It is so."}}}
	agent.ends["Why?"] = runner.Reply{Text: "It is so."}
	_, _, reasoned := ask(map[string]any{"messages": talk("user", "Why?")}, nil)
	if message := reasoned["choices"].([]any)[0].(map[string]any)["message"].(map[string]any); message["content"] != "It is so." ||
		message["reasoning_content"] != "First the facts.\n\nThen the answer." {
		t.Errorf("the answer with its reasoning is %v", message)
	}
	if _, thought := choice["message"].(map[string]any)["reasoning_content"]; thought {
		t.Errorf("an answer the agent reasoned nothing for tells reasoning: %v", choice["message"])
	}
}

func TestChatCompletionsAnswerOnce(t *testing.T) {
	a, cfg, agent, at := answering(t)
	body := map[string]any{"messages": talk("user", "Charge the card")}
	keyed := map[string]string{"Idempotency-Key": "order-1"}
	_, _, first := call(t, http.MethodPost, at+"/v1/chat/completions", body, keyed)
	_, headers, again := call(t, http.MethodPost, at+"/v1/chat/completions", body, keyed)
	if len(agent.runs()) != 1 || first["id"] != again["id"] || headers.Get("Idempotency-Replayed") != "true" || answer(t, again) != "You said: Charge the card" {
		t.Fatalf("a request sent twice under one key ran %d times: %v then %v", len(agent.runs()), first, again)
	}
	// Another request under the same key is another request, and so is the same request under no key
	call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Charge another card")}, keyed)
	call(t, http.MethodPost, at+"/v1/chat/completions", body, nil)
	if len(agent.runs()) != 3 {
		t.Errorf("the agent ran %d times", len(agent.runs()))
	}
	// The answer kept for a request sent again is a file of its own, kept a day: after that the request is one to answer again, and
	// the file goes with the next thing the profile keeps
	kept, _ := os.ReadDir(filepath.Join(cfg.ProfileDir("default"), "api", "replays"))
	index, _ := os.ReadFile(filepath.Join(cfg.ProfileDir("default"), "api", "state.json"))
	if len(kept) != 1 || strings.Contains(string(index), "Charge another card") || !strings.Contains(string(index), `"replays"`) {
		t.Errorf("%d files hold the answers kept, beside %s", len(kept), index)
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
		t.Errorf("a request sent again after a day ran the agent %d times, replayed %q", len(agent.runs()), headers.Get("Idempotency-Replayed"))
	}
	if kept, _ = os.ReadDir(filepath.Join(cfg.ProfileDir("default"), "api", "replays")); len(kept) != 1 {
		t.Errorf("%d files are kept for the one answer of late", len(kept))
	}
	// A profile answers no more requests at once than its settings say, and says when to try again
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
			t.Fatal("the slow request never reached the agent")
		}
	}
	status, headers, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Too many")}, nil)
	if status != http.StatusTooManyRequests || headers.Get("Retry-After") != "1" || got["error"].(map[string]any)["code"] != "rate_limit_exceeded" {
		t.Errorf("a request past the most a profile answers at once gave %d %v", status, got)
	}
	close(agent.hold)
	if status := <-done; status != http.StatusOK {
		t.Errorf("the slow request gave %d", status)
	}
}

// The events of a stream, each as its name and its data
func streamed(t *testing.T, at string, body map[string]any) (http.Header, [][2]string) {
	t.Helper()
	data, _ := json.Marshal(body)
	response, err := http.Post(at, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("the stream began as %d %s", response.StatusCode, response.Header.Get("Content-Type"))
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

// A tool of the test's own that says what its calls work on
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
		t.Error("the stream names no session")
	}
	var text, thought, reason string
	var tools, prompts []string
	usage := map[string]any{}
	for i, event := range events {
		if event[1] == "[DONE]" {
			if i != len(events)-1 {
				t.Errorf("the stream went on after it said it was done: %q", events[i:])
			}
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(event[1]), &data); err != nil {
			t.Fatalf("an event holds %q: %v", event[1], err)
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
				t.Errorf("a piece is told as %v", data)
			}
			choice := data["choices"].([]any)[0].(map[string]any)
			delta := choice["delta"].(map[string]any)
			if i == 0 && delta["role"] != "assistant" {
				t.Errorf("the stream began with %v", delta)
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
		t.Errorf("the stream wrote %q after thinking %q, ended as %q and used %v", text, thought, reason, usage)
	}
	if strings.Join(tools, ", ") != "terminal call-1 running as 💻 Run command: df -h, unknown_tool call-0 running as ⚙️ unknown_tool: unknown_tool, "+
		"terminal call-1 completed" || len(prompts) != 1 || !strings.HasPrefix(prompts[0], "ap-1 of run_") {
		t.Errorf("the stream told the tools as %q and the prompts as %q", tools, prompts)
	}
	if drove := agent.runs(); len(drove) != 1 || drove[0].Unattended {
		t.Errorf("a stream that carries its prompts was run as %+v", drove)
	}
	// A reply that was never written piece by piece is sent whole, a failure says why, and a profile that tells no tools tells none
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
			t.Errorf("a profile that tells no tools told %q", event)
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
		t.Errorf("a reply that failed wrote %q and ended as %v", whole, last)
	}
	// A reply nobody listens to any more is stopped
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
			t.Fatal("a reply nobody listens to went on")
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
	// Programs are told the names as they are written, never what the variables they name hold
	status, _, listed := call(t, http.MethodGet, at+"/v1/models", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("models gave %d %v", status, listed)
	}
	var told []string
	for _, one := range listed["data"].([]any) {
		model := one.(map[string]any)
		parent, _ := model["parent"].(string)
		told = append(told, model["id"].(string)+" root "+model["root"].(string)+" of "+parent)
	}
	if len(told) != 2 || told[0] != "${ICEBATH_TEST_AGENT_NAME} root ${ICEBATH_TEST_AGENT_NAME} of " ||
		told[1] != "fast root ${ICEBATH_TEST_ROUTE_MODEL} of ${ICEBATH_TEST_AGENT_NAME}" {
		t.Errorf("the models are listed as %q", told)
	}
	if _, _, capabilities := call(t, http.MethodGet, at+"/v1/capabilities", nil, nil); capabilities["model"] != "${ICEBATH_TEST_AGENT_NAME}" {
		t.Errorf("the capabilities name the agent %v", capabilities["model"])
	}
	// A request answered by the agent is told its name as written
	_, _, got := call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"messages": talk("user", "Who answers?")}, nil)
	if got["model"] != "${ICEBATH_TEST_AGENT_NAME}" {
		t.Errorf("an answer of the agent names %v", got["model"])
	}
	// The agent answers a program that names it either way, and a name of the profile's own runs the model its variable holds
	for _, name := range []string{"${ICEBATH_TEST_AGENT_NAME}", "helper-of-the-team"} {
		call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"model": name, "messages": talk("user", "Named "+name)}, nil)
		drove := agent.runs()
		if last := drove[len(drove)-1]; last.Text != "Named "+name || last.Model != "" || last.Provider != "" {
			t.Errorf("a request naming the agent as %s was run by %+v", name, last)
		}
	}
	call(t, http.MethodPost, at+"/v1/chat/completions", map[string]any{"model": "fast", "messages": talk("user", "Quick")}, nil)
	if drove := agent.runs(); drove[len(drove)-1].Provider != "acme" || drove[len(drove)-1].Model != "small-of-the-team" {
		t.Errorf("a name of the profile's own was run by %+v", drove[len(drove)-1])
	}
}
