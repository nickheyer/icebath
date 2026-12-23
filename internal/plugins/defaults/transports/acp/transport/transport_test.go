package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// kinds provides a test ACP provider spec backed by sh.
type kinds struct{}

func (kinds) Specs() []provider.Spec {
	return []provider.Spec{{Name: "robot", DisplayName: "Robot", BaseURL: "acp://robot", Mode: provider.ModeACP, Auth: provider.AuthOAuth,
		ProcessCommand: "sh", ProcessArgs: []string{"--stdio"},
		ProcessCommandEnvVars: []string{"ROBOT_COMMAND"}, ProcessArgsEnvVar: "ROBOT_ARGS",
		AccountCard: map[string]string{"cli_command": "robot login", "install": "npm install -g robot"}}}
}

// program implements a mock ACP agent over stdio pipes.
type program struct {
	t    *testing.T
	conn *acp.Conn
	mu   sync.Mutex
	// Recorded launches and RPC requests.
	launched []launch
	hello    []acp.InitializeRequest
	made     []acp.SessionRequest
	prompts  []string
	picked   []string
	stopped  []string
	// Configured session state and responses.
	state   acp.SessionState
	refuse  map[string]error
	answer  func(p *program, session string) (acp.PromptResponse, error)
	dies    string
	exited  chan struct{}
	starts  int
	started chan struct{}
}

func (p *program) Request(ctx context.Context, method string, params json.RawMessage) (any, error) {
	p.mu.Lock()
	refused := p.refuse[method]
	p.mu.Unlock()
	if refused != nil {
		return nil, refused
	}
	switch method {
	case acp.MethodInitialize:
		var request acp.InitializeRequest
		json.Unmarshal(params, &request)
		p.mu.Lock()
		p.hello = append(p.hello, request)
		p.mu.Unlock()
		return acp.InitializeResponse{ProtocolVersion: acp.ProtocolVersion, AuthMethods: []acp.AuthMethod{}}, nil
	case acp.MethodSessionNew:
		var request acp.SessionRequest
		json.Unmarshal(params, &request)
		p.mu.Lock()
		p.made = append(p.made, request)
		state := p.state
		p.mu.Unlock()
		return state, nil
	case acp.MethodSessionSetModel:
		var request acp.SetSessionModelRequest
		json.Unmarshal(params, &request)
		p.mu.Lock()
		p.picked = append(p.picked, "model "+request.ModelID)
		p.mu.Unlock()
		return struct{}{}, nil
	case acp.MethodSessionSetConfigOption:
		var request acp.SetSessionConfigOptionRequest
		json.Unmarshal(params, &request)
		p.mu.Lock()
		p.picked = append(p.picked, "option "+request.ConfigID+"="+request.Value.(string))
		p.mu.Unlock()
		return acp.SetSessionConfigOptionResponse{ConfigOptions: []acp.SessionConfigOption{}}, nil
	case acp.MethodSessionPrompt:
		var request acp.PromptRequest
		json.Unmarshal(params, &request)
		p.mu.Lock()
		p.prompts = append(p.prompts, request.Prompt[0].Text.Text)
		answer := p.answer
		p.mu.Unlock()
		if answer == nil {
			return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
		}
		return answer(p, request.SessionID)
	}
	return nil, acp.MethodNotFound(method)
}

func (p *program) Notification(_ context.Context, method string, _ json.RawMessage) {
	p.mu.Lock()
	p.stopped = append(p.stopped, method)
	p.mu.Unlock()
}

// says emits a streamed agent message or thought notification.
func (p *program) says(session, text string, thinking bool) {
	chunk := &acp.MessageChunk{Content: acp.TextBlock(text)}
	update := acp.SessionUpdate{AgentMessage: chunk}
	if thinking {
		update = acp.SessionUpdate{AgentThought: chunk}
	}
	if err := p.conn.Notify(acp.MethodSessionUpdate, acp.SessionNotification{SessionID: session, Update: update}); err != nil {
		p.t.Errorf("failed to send notification: %v", err)
	}
}

// start launches the mock ACP agent over in-memory pipes.
func (p *program) start(ctx context.Context, l launch) (*process, error) {
	p.mu.Lock()
	p.launched = append(p.launched, l)
	dies := p.dies
	p.starts++
	p.mu.Unlock()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	started := &process{in: inW, out: outR, done: make(chan struct{})}
	var once sync.Once
	started.stop = func() {
		once.Do(func() {
			inW.Close()
			outW.Close()
			close(started.done)
		})
	}
	if dies != "" {
		// Simulate immediate exit with stderr output.
		started.tail, started.code = []string{dies}, 3
		go func() {
			io.Copy(io.Discard, inR)
		}()
		outW.Close()
		close(started.done)
		started.stop = func() { once.Do(func() { inW.Close() }) }
		return started, nil
	}
	p.conn = acp.NewConn(inR, outW, p)
	go p.conn.Serve(context.Background())
	return started, nil
}

// wired sets up a test ACP registrant, client, config, mock agent, and home directory.
func wired(t *testing.T) (*registrant, *client, *config.Config, *program, string) {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("ROBOT_COMMAND", "")
	t.Setenv("ROBOT_ARGS", "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	providers.Register(kinds{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	settings := cfg.In("default")
	instance, err := providers.Add(settings, "robot", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	fake := &program{t: t, state: acp.SessionState{SessionID: "s-1"}, refuse: map[string]error{}}
	r := &registrant{config: settings, providers: &providers.Registry, start: fake.start}
	route := provider.Route{Provider: instance.ID, Spec: "robot", Model: "robot", Mode: provider.ModeACP}
	made, err := r.Factories()[provider.ModeACP](route)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return r, made.(*client), settings, fake, home
}

func TestAProgramAnswersARequest(t *testing.T) {
	_, c, cfg, fake, home := wired(t)
	fake.state.Models = &acp.SessionModelState{CurrentModelID: "small", AvailableModels: []acp.ModelInfo{{ModelID: "small"}, {ModelID: "large"},
		{ModelID: "closed", Meta: acp.Meta{"copilotEnablement": "disabled"}}}}
	fake.answer = func(p *program, session string) (acp.PromptResponse, error) {
		p.says(session, "Let me see.", true)
		p.says(session, "The disk is ", false)
		p.says(session, "nearly full. <tool", false)
		p.says(session, `_call>{"id":"c1","type":"function","function":{"name":"terminal","arguments":"{\"command\":\"df\"}"}}</tool_call>`, false)
		cached := 4
		return acp.PromptResponse{StopReason: acp.StopEndTurn, Usage: &acp.Usage{InputTokens: 30, OutputTokens: 9, CachedReadTokens: &cached}}, nil
	}
	c.route.Model = "large"
	var mu sync.Mutex
	var heard []string
	response, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Be brief."}, {Role: sessionsv1.Role_ROLE_USER, Text: "How full is the disk?"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "c0", Name: "terminal", Arguments: `{"command":"ls"}`}}},
		{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: "c0", ToolName: "terminal", Text: "bin etc"},
	}, Tools: []map[string]any{{"type": "function", "function": map[string]any{"name": "terminal", "description": "Run a command",
		"parameters": map[string]any{"type": "object"}}}, {"type": "function", "function": map[string]any{"name": " "}}}},
		func(event provider.StreamEvent) error {
			mu.Lock()
			heard = append(heard, string(event.Kind)+" "+event.Text)
			mu.Unlock()
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	// Verify parsed text, reasoning, and tool call.
	message := response.Message
	if message.GetText() != "The disk is nearly full." || message.GetReasoning() != "Let me see." || response.FinishReason != "tool_calls" ||
		len(message.GetToolCalls()) != 1 || message.GetToolCalls()[0].GetId() != "c1" || message.GetToolCalls()[0].GetName() != "terminal" ||
		message.GetToolCalls()[0].GetArguments() != `{"command":"df"}` {
		t.Errorf("unexpected reply %+v, finish=%q", message, response.FinishReason)
	}
	if used := response.Usage; used == nil || used.Input != 26 || used.CacheRead != 4 || used.Output != 9 {
		t.Errorf("unexpected usage %+v", response.Usage)
	}
	// Streamed output must omit the <tool_call> tag.
	if told := strings.Join(heard, " | "); told != "reasoning_delta Let me see. | text_delta The disk is  | text_delta nearly full. " {
		t.Errorf("unexpected streamed events: %q", told)
	}
	// Verify working directory, env, handshake, and model selection.
	if len(fake.launched) != 1 || !strings.HasSuffix(fake.launched[0].command, "/sh") || strings.Join(fake.launched[0].args, " ") != "--stdio" ||
		fake.launched[0].dir != home || fake.launched[0].env["HOME"] != home {
		t.Errorf("unexpected launches: %+v", fake.launched)
	}
	if len(fake.hello) != 1 || fake.hello[0].ProtocolVersion != acp.ProtocolVersion || fake.hello[0].ClientInfo.Name != "icebath" ||
		!fake.hello[0].ClientCapabilities.FS.ReadTextFile || len(fake.made) != 1 || fake.made[0].Cwd != home || fake.made[0].MCPServers == nil {
		t.Errorf("unexpected handshake %+v or session %+v", fake.hello, fake.made)
	}
	if strings.Join(fake.picked, ",") != "model large" {
		t.Errorf("unexpected model selection: %q", fake.picked)
	}
	// Verify prompt structure: preamble, tools, transcript, and trailing instruction.
	asked := fake.prompts[0]
	for _, part := range []string{"You are being used as the active ACP agent backend for icebath.", "Available tools (OpenAI function schema).",
		`[{"description":"Run a command","name":"terminal","parameters":{"type":"object"}}]`, "Conversation transcript:\n\nSystem:\nBe brief.\n\nUser:\nHow full is the disk?",
		`Assistant:` + "\n" + `<tool_call>{"function":{"arguments":"{\"command\":\"ls\"}","name":"terminal"},"id":"c0","type":"function"}</tool_call>`,
		"Tool (result of terminal, call c0):\nbin etc", "Continue the conversation from the latest user request."} {
		if !strings.Contains(asked, part) {
			t.Errorf("prompt missing %q:\n%s", part, asked)
		}
	}
	if !strings.HasSuffix(asked, "Continue the conversation from the latest user request.") {
		t.Errorf("unexpected prompt suffix:\n%s", asked)
	}
	// Replies without tool calls flush buffered prefixes; unoffered models emit a status warning; placeholder model skips selection.
	fake.answer = func(p *program, session string) (acp.PromptResponse, error) {
		p.says(session, "It is <tool", false)
		return acp.PromptResponse{StopReason: acp.StopMaxTokens}, nil
	}
	fake.picked, heard = nil, nil
	c.route.Model = "closed"
	response, err = c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "And?"}}},
		func(event provider.StreamEvent) error {
			mu.Lock()
			heard = append(heard, string(event.Kind)+" "+event.Text)
			mu.Unlock()
			return nil
		})
	if err != nil || response.Message.GetText() != "It is <tool" || response.FinishReason != "length" || response.Usage != nil || len(fake.picked) != 0 {
		t.Errorf("unexpected truncated reply %+v, err=%v, picked=%q", response, err, fake.picked)
	}
	if told := strings.Join(heard, " | "); !strings.Contains(told, "status Robot could not switch to model closed") ||
		!strings.Contains(told, "available models: small and large") || !strings.HasSuffix(told, "text_delta It is  | text_delta <tool") {
		t.Errorf("unexpected truncated stream events: %q", told)
	}
	c.route.Model = "robot"
	if _, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}, nil); err != nil ||
		len(fake.picked) != 0 {
		t.Errorf("placeholder model request gave err=%v, picked=%q", err, fake.picked)
	}
}

func TestAProgramIsSetToAModelByAnOption(t *testing.T) {
	r, c, cfg, fake, _ := wired(t)
	fake.state.ConfigOptions = []acp.SessionConfigOption{{ID: "effort", Category: "thought_level", Value: "low", Choices: []acp.ConfigChoice{{Value: "low"}}},
		{ID: "picker", Category: "model", Value: "small", Choices: []acp.ConfigChoice{{Value: "small"}, {Value: "closed", Meta: acp.Meta{"copilotEnablement": "Disabled"}}},
			Groups: []acp.ConfigGroup{{Group: "big", Name: "Big", Options: []acp.ConfigChoice{{Value: "large"}, {Value: "small"}}}}}}
	fake.state.Models = &acp.SessionModelState{AvailableModels: []acp.ModelInfo{{ModelID: "legacy"}}}
	c.route.Model = "large"
	if _, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(fake.picked, ",") != "option picker=large" {
		t.Errorf("unexpected model selection: %q", fake.picked)
	}
	// List returns enabled models from the model config option without exposing file capabilities.
	offered, ok := r.List(context.Background(), &models.Env{Config: cfg, Route: c.route})
	var ids []string
	for _, row := range offered {
		ids = append(ids, row.ID)
		if row.Kind != "chat" || row.Default != (row.ID == "small") || row.Rank != len(ids) {
			t.Errorf("unexpected listed model: %+v", row)
		}
	}
	slices.Sort(ids)
	if !ok || strings.Join(ids, ",") != "large,small" {
		t.Errorf("unexpected model list: %q, ok=%v", ids, ok)
	}
	if last := fake.hello[len(fake.hello)-1]; last.ClientCapabilities.FS.ReadTextFile || last.ClientCapabilities.FS.WriteTextFile {
		t.Errorf("model listing exposed file capabilities: %+v", last.ClientCapabilities.FS)
	}
	// Non-ACP routes and agents without models return no model list.
	if _, ok := r.List(context.Background(), &models.Env{Config: cfg, Route: provider.Route{Provider: c.route.Provider,
		Mode: provider.ModeChatCompletions}}); ok {
		t.Error("listed models for non-ACP route")
	}
	fake.state = acp.SessionState{SessionID: "s-2"}
	if offered, ok := r.List(context.Background(), &models.Env{Config: cfg, Route: c.route}); ok || len(offered) != 0 {
		t.Errorf("expected no models, got %v", offered)
	}
}

func TestWhatAProgramAsksOfIcebath(t *testing.T) {
	_, c, cfg, fake, home := wired(t)
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), []byte("one\r\ntwo\nthree\nfour\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(home), "secret.txt")
	os.WriteFile(outside, []byte("secret"), 0o600)
	os.Symlink(outside, filepath.Join(home, "link.txt"))
	var got []string
	ask := func(p *program, method string, params, result any) {
		err := p.conn.Call(context.Background(), method, params, result)
		said := "ok"
		if err != nil {
			said = err.Error()
		}
		got = append(got, method+": "+said)
	}
	fake.answer = func(p *program, session string) (acp.PromptResponse, error) {
		var read acp.ReadTextFileResponse
		ask(p, acp.MethodFSReadTextFile, acp.ReadTextFileRequest{SessionID: session, Path: filepath.Join(home, "notes.txt")}, &read)
		got = append(got, read.Content)
		line, limit := 2, 2
		ask(p, acp.MethodFSReadTextFile, acp.ReadTextFileRequest{SessionID: session, Path: filepath.Join(home, "notes.txt"), Line: &line, Limit: &limit}, &read)
		got = append(got, read.Content)
		ask(p, acp.MethodFSReadTextFile, acp.ReadTextFileRequest{SessionID: session, Path: filepath.Join(home, "missing.txt")}, &read)
		got = append(got, read.Content)
		ask(p, acp.MethodFSReadTextFile, acp.ReadTextFileRequest{SessionID: session, Path: outside}, nil)
		ask(p, acp.MethodFSReadTextFile, acp.ReadTextFileRequest{SessionID: session, Path: filepath.Join(home, "link.txt")}, nil)
		ask(p, acp.MethodFSReadTextFile, acp.ReadTextFileRequest{SessionID: session, Path: "notes.txt"}, nil)
		ask(p, acp.MethodFSWriteTextFile, acp.WriteTextFileRequest{SessionID: session, Path: filepath.Join(home, "made", "out.txt"), Content: "written"}, nil)
		ask(p, acp.MethodFSWriteTextFile, acp.WriteTextFileRequest{SessionID: session, Path: filepath.Join(home, "..", "escaped.txt"), Content: "x"}, nil)
		var allowed acp.RequestPermissionResponse
		ask(p, acp.MethodSessionRequestPermission, acp.RequestPermissionRequest{SessionID: session, Options: []acp.PermissionOption{{OptionID: "yes", Kind: acp.AllowOnce}}}, &allowed)
		got = append(got, "permission cancelled: "+map[bool]string{true: "yes", false: "no"}[allowed.Outcome.Cancelled])
		ask(p, acp.MethodTerminalCreate, map[string]any{"sessionId": session, "command": "ls"}, nil)
		p.says(session, "Done.", false)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	}
	response, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Go"}}}, nil)
	if err != nil || response.Message.GetText() != "Done." || response.FinishReason != "stop" {
		t.Fatalf("unexpected reply %+v, err=%v", response, err)
	}
	want := []string{"fs/read_text_file: ok", "one\ntwo\nthree\nfour\n", "fs/read_text_file: ok", "two\nthree\n", "fs/read_text_file: ok", "",
		"fs/read_text_file: Invalid params: Path " + outside + " is outside the session directory " + home + ".",
		"fs/read_text_file: Invalid params: Path " + outside + " is outside the session directory " + home + ".",
		"fs/read_text_file: Invalid params: File path must be absolute.", "fs/write_text_file: ok",
		"fs/write_text_file: Invalid params: Path " + filepath.Join(filepath.Dir(home), "escaped.txt") + " is outside the session directory " + home + ".",
		"session/request_permission: ok", "permission cancelled: yes", "terminal/create: Method not found"}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("unexpected ACP responses\n%q\nwant\n%q", got, want)
	}
	if written, err := os.ReadFile(filepath.Join(home, "made", "out.txt")); err != nil || string(written) != "written" {
		t.Errorf("unexpected written file content %q, err=%v", written, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(home), "escaped.txt")); err == nil {
		t.Error("agent wrote outside the session directory")
	}
}

func TestAProgramThatDoesNotAnswer(t *testing.T) {
	r, c, cfg, fake, _ := wired(t)
	request := &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}
	failure := func(err error) *provider.APIError {
		t.Helper()
		failed, ok := errors.AsType[*provider.APIError](err)
		if !ok {
			t.Fatalf("expected *provider.APIError, got %v", err)
		}
		return failed
	}
	// Unauthenticated agents surface ErrAuth with login instructions.
	fake.refuse[acp.MethodSessionNew] = acp.AuthRequired("no token")
	_, err := c.Stream(context.Background(), request, nil)
	if failed := failure(err); failed.Kind != provider.ErrAuth || failed.Error() != "Robot is not signed in. Run robot login in a terminal to sign in, then resend your message." {
		t.Errorf("unexpected auth error %q (kind=%s)", failed.Error(), failed.Kind)
	}
	fake.refuse = map[string]error{acp.MethodSessionPrompt: acp.InternalError("the model is down")}
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); failed.Own || failed.Kind != provider.ErrServer ||
		failed.Message != "Robot rejected session/prompt: Internal error: the model is down." {
		t.Errorf("unexpected prompt rejection own=%v kind=%s msg=%q", failed.Own, failed.Kind, failed.Message)
	}
	// Early exits include stderr output and flag the retired gh-copilot extension.
	fake.refuse = map[string]error{}
	fake.dies = "fatal: no such subcommand"
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); !strings.HasPrefix(failed.Error(), "Robot exited before answering initialize. Output: fatal: no such subcommand") {
		t.Errorf("unexpected early-exit error %q", failed.Error())
	}
	fake.dies = "The gh-copilot extension has been deprecated"
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); !strings.Contains(failed.Error(), "npm install -g @github/copilot") || failed.Kind != provider.ErrInvalidRequest {
		t.Errorf("unexpected retired-extension error %q", failed.Error())
	}
	// Canceled requests notify session/cancel; timed-out requests report ErrNetwork.
	fake.dies = ""
	going := make(chan struct{})
	fake.answer = func(p *program, session string) (acp.PromptResponse, error) {
		close(going)
		time.Sleep(300 * time.Millisecond)
		return acp.PromptResponse{StopReason: acp.StopCancelled}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-going
		cancel()
	}()
	if _, err := c.Stream(ctx, request, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		fake.mu.Lock()
		told := strings.Join(fake.stopped, ",")
		fake.mu.Unlock()
		if strings.Contains(told, acp.MethodSessionCancel) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %s notification, got %q", acp.MethodSessionCancel, told)
		}
	}
	fake.answer = func(p *program, session string) (acp.PromptResponse, error) {
		time.Sleep(time.Second)
		return acp.PromptResponse{}, nil
	}
	late := *request
	late.Deadline = time.Now().Add(100 * time.Millisecond)
	_, err = c.Stream(context.Background(), &late, nil)
	if failed := failure(err); failed.Kind != provider.ErrNetwork || failed.Error() != "Robot timed out waiting for session/prompt." {
		t.Errorf("unexpected timeout error %q", failed.Error())
	}
	// Missing binaries report installation/env hints and fail readiness checks.
	t.Setenv("ROBOT_COMMAND", "no-such-robot-program")
	before := fake.starts
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); failed.Error() != "Robot could not start: executable \"no-such-robot-program\" was not found. "+
		"Install it with npm install -g robot, or set ROBOT_COMMAND to its path." || fake.starts != before {
		t.Errorf("unexpected missing-binary error %q after %d starts", failed.Error(), fake.starts-before)
	}
	instance, _ := r.providers.Instance(cfg, c.route.Provider)
	outside := credentials.Account{Provider: instance, Fields: instance.Settings}
	if _, ok := r.Credential(outside); ok {
		t.Error("expected Credential to return false for missing binary")
	}
	if why, ok := r.Why(outside); !ok || why != "Executable no-such-robot-program was not found. Install it with npm install -g robot, "+
		"or set ROBOT_COMMAND to its path." {
		t.Errorf("unexpected Why output %q", why)
	}
	t.Setenv("ROBOT_COMMAND", "")
	if found, ok := r.Credential(outside); !ok || !strings.HasSuffix(found.Source, "/sh") || found.Origin != credentials.External {
		t.Errorf("unexpected Credential result %+v, ok=%v", found, ok)
	}
	// Env args are parsed with shell splitting.
	t.Setenv("ROBOT_ARGS", `--stdio --name "big robot"`)
	command, args, err := instance.Launch(cfg.LookupEnv)
	if err != nil || command != "sh" || strings.Join(args, "|") != "--stdio|--name|big robot" {
		t.Errorf("unexpected Launch result %q %q, err=%v", command, args, err)
	}
	t.Setenv("ROBOT_ARGS", `--name "unclosed`)
	if _, _, err := instance.Launch(cfg.LookupEnv); err == nil {
		t.Error("expected Launch error for unclosed quote in ROBOT_ARGS")
	}
}

func TestProgramsThatDoNotSpeakTheProtocol(t *testing.T) {
	r, c, cfg, fake, home := wired(t)
	// Binaries without --acp in --help are rejected before spawning.
	script := func(name, help string) string {
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nif [ \"$1\" = \"--help\" ]; then\n  printf '%s\\n' \""+help+"\"\n  exit 0\nfi\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("ROBOT_ARGS", "--acp --stdio")
	t.Setenv("ROBOT_COMMAND", script("oldrobot", "Usage: robot [--stdio] [--version]"))
	_, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}, nil)
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || !strings.Contains(failed.Error(), "has no --acp option") || fake.starts != 0 {
		t.Errorf("unexpected error for binary without --acp: %v (starts=%d)", err, fake.starts)
	}
	t.Setenv("ROBOT_COMMAND", script("newrobot", "Usage: robot [--acp] [--stdio]"))
	if _, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}, nil); err != nil ||
		fake.starts != 1 {
		t.Errorf("unexpected error for binary with --acp: %v (starts=%d)", err, fake.starts)
	}
	if _, asked := r.probed.Load(filepath.Join(home, "newrobot")); !asked {
		t.Error("--help probe result was not cached")
	}
}

func TestRoutesThatNameWhatAnswers(t *testing.T) {
	r, c, cfg, fake, _ := wired(t)
	request := &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}
	// Routes with an explicit Command override provider defaults.
	own := &client{r: r, route: provider.Route{Provider: "acp", Spec: "acp", Mode: provider.ModeACP, Command: "sh", Args: []string{"-s", "--"}}}
	if _, err := own.Stream(context.Background(), request, nil); err != nil {
		t.Fatal(err)
	}
	if last := fake.launched[len(fake.launched)-1]; !strings.HasSuffix(last.command, "/sh") || strings.Join(last.args, " ") != "-s --" {
		t.Errorf("unexpected explicit-command launch: %+v", last)
	}
	// Routes targeting a provider kind directly fall back to kind defaults.
	kind := &client{r: r, route: provider.Route{Provider: "robot", Spec: "robot", Mode: provider.ModeACP}}
	if _, err := r.providers.Remove(context.Background(), cfg, c.route.Provider); err != nil {
		t.Fatal(err)
	}
	if _, err := kind.Stream(context.Background(), request, nil); err != nil {
		t.Fatal(err)
	}
	if last := fake.launched[len(fake.launched)-1]; !strings.HasSuffix(last.command, "/sh") || strings.Join(last.args, " ") != "--stdio" {
		t.Errorf("unexpected kind-fallback launch: %+v", last)
	}
	// Unknown providers return an error.
	lost := &client{r: r, route: provider.Route{Provider: "gone", Spec: "gone", Mode: provider.ModeACP}}
	if _, err := lost.Stream(context.Background(), request, nil); err == nil || !strings.Contains(err.Error(), "Provider gone is no longer configured") {
		t.Errorf("unexpected error for unknown provider: %v", err)
	}
}

func TestAProgramOfThisComputerIsStartedAndEnded(t *testing.T) {
	r, c, cfg, _, home := wired(t)
	// End-to-end test using a real sh script speaking ACP over stdio.
	var programs []*process
	r.start = func(ctx context.Context, l launch) (*process, error) {
		p, err := start(ctx, l)
		if err == nil {
			programs = append(programs, p)
		}
		return p, err
	}
	// Wait for the latest process to exit.
	ended := func(wait time.Duration) bool {
		select {
		case <-programs[len(programs)-1].done:
			return true
		case <-time.After(wait):
			return false
		}
	}
	script := func(name, body string) string {
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("ROBOT_COMMAND", script("robot", `echo "started in $(pwd) with $1" >> "$HOME/robot.log"
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"authMethods":[]}}\n' "$id" ;;
    *'"method":"session/new"'*) printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sh-1"}}\n' "$id" ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sh-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hello from a real program."}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":4,"totalTokens":9}}}\n' "$id" ;;
  esac
done
echo "ended" >> "$HOME/robot.log"
`))
	request := &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}
	response, err := c.Stream(context.Background(), request, nil)
	if err != nil || response.Message.GetText() != "Hello from a real program." || response.Usage == nil || response.Usage.Output != 4 {
		t.Fatalf("unexpected real-script response %+v, err=%v", response, err)
	}
	// Verify the script ran in the session directory and exited cleanly.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		logged, _ := os.ReadFile(filepath.Join(home, "robot.log"))
		if string(logged) == "started in "+home+" with --stdio\nended\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected script log: %q", logged)
		}
	}
	// Immediate exits include buffered stderr lines.
	t.Setenv("ROBOT_COMMAND", script("broken", "echo 'first line' >&2\necho 'robot: no license found' >&2\nexit 3\n"))
	_, err = c.Stream(context.Background(), request, nil)
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || failed.Error() != "Robot exited before answering initialize. Output: "+
		"first line\nrobot: no license found." {
		t.Errorf("unexpected error for immediate exit: %v", err)
	}
	t.Setenv("ROBOT_COMMAND", script("silent", "exit 4\n"))
	_, err = c.Stream(context.Background(), request, nil)
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || failed.Error() != "Robot exited before answering initialize. Output: exit code 4." {
		t.Errorf("unexpected error for silent exit: %v", err)
	}
	// Timed-out processes ignoring SIGTERM are killed after endGrace.
	t.Setenv("ROBOT_COMMAND", script("stubborn", "trap '' TERM\nwhile :; do sleep 1; done\n"))
	late := *request
	late.Deadline = time.Now().Add(300 * time.Millisecond)
	began := time.Now()
	_, err = c.Stream(context.Background(), &late, nil)
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || failed.Kind != provider.ErrNetwork || time.Since(began) > 10*time.Second {
		t.Errorf("unexpected error for unresponsive script: %v after %s", err, time.Since(began))
	}
	// Stream returns before exit; the process is killed after the grace period.
	if !ended(closeGrace + endGrace + 10*time.Second) {
		t.Fatal("unresponsive process still running after grace period")
	}
	// Close kills remaining processes immediately.
	late.Deadline = time.Now().Add(300 * time.Millisecond)
	if _, err = c.Stream(context.Background(), &late, nil); err == nil {
		t.Fatal("expected timeout error from unresponsive process")
	}
	began = time.Now()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// Without immediate kill on Close, the process would survive until endGrace.
	if gone := ended(time.Second); !gone || time.Since(began) >= endGrace {
		t.Errorf("process exit on Close: gone=%v after %s, want immediate kill", gone, time.Since(began))
	}
	left := -1
	for deadline := time.Now().Add(5 * time.Second); left != 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		r.running.mu.Lock()
		left = len(r.running.held)
		r.running.mu.Unlock()
	}
	if left != 0 {
		t.Errorf("%d processes still tracked after exit", left)
	}
}

func TestCallsAProgramWrites(t *testing.T) {
	for reply, want := range map[string]string{
		"Plain words.": "Plain words. <>",
		"":             " <>",
		`Before <tool_call>{"function":{"name":"read","arguments":{"path":"a.txt"}}}</tool_call> between <tool_call>
			{"id":"x","type":"function","function":{"name":"write","arguments":"{}"}}  </tool_call> after`: `Before
between
after <acp_call_1 read {"path":"a.txt"}, x write {}>`,
		`<tool_call>{"function":{"name":" "}}</tool_call>kept`:                                                                        "kept <>",
		`<tool_call>{not json}</tool_call>`:                                                                                           " <>",
		`Bare {"id":"b1","type":"function","function":{"name":"list","arguments":"{}"}} done`:                                         "Bare\ndone <b1 list {}>",
		`<tool_call>{"function":{"name":"one"}}</tool_call> {"id":"b2","type":"function","function":{"name":"two","arguments":"{}"}}`: `{"id":"b2","type":"function","function":{"name":"two","arguments":"{}"}} <acp_call_1 one {}>`,
	} {
		calls, text := extract(reply)
		var told []string
		for _, call := range calls {
			told = append(told, call.GetId()+" "+call.GetName()+" "+call.GetArguments())
		}
		if got := text + " <" + strings.Join(told, ", ") + ">"; got != want {
			t.Errorf("extract(%q) = %q, want %q", reply, got, want)
		}
	}
	for reply, want := range map[string]int{"Hello": 5, "Hello <": 6, "Hello <tool": 6, "Hello <tool_call>{": 6, "<tool_cal": 0, "a < b": 5, "x <tool_calx": 12} {
		if got := shown(reply); got != want {
			t.Errorf("shown(%q) = %d, want %d", reply, got, want)
		}
	}
}

// testLocalReg provides a minimal local sh-backed terminal backend for ACP transport tests without importing terminal plugins.
type testLocalReg struct{}

func (testLocalReg) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:  "local",
		Title: "Local",
		Create: func(_ context.Context, spec *terminal.Spec) (terminal.Environment, error) {
			return &testLocalEnv{cwd: spec.Cwd}, nil
		},
	}}
}

type testLocalEnv struct {
	mu  sync.Mutex
	cwd string
}

func (e *testLocalEnv) Execute(ctx context.Context, command string, opts terminal.Exec) (*terminal.Result, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = opts.Cwd
	out, err := cmd.CombinedOutput()
	code := 0
	if exited, ok := errors.AsType[*exec.ExitError](err); ok {
		code = exited.ExitCode()
		err = nil
	}
	return &terminal.Result{Output: string(out), Code: code}, err
}

func (e *testLocalEnv) Command(_ context.Context, script, dir string) (terminal.Command, error) {
	return terminal.Command{Argv: []string{"sh", "-c", script}, Dir: dir, Env: os.Environ()}, nil
}

func (e *testLocalEnv) Cleanup(bool) error      { return nil }
func (e *testLocalEnv) Backend() string         { return "local" }
func (e *testLocalEnv) Cwd() string             { e.mu.Lock(); defer e.mu.Unlock(); return e.cwd }
func (e *testLocalEnv) SetCwd(cwd string)       { e.mu.Lock(); e.cwd = cwd; e.mu.Unlock() }
func (e *testLocalEnv) TempDir() string         { return os.TempDir() }
func (e *testLocalEnv) Mount() (string, string) { return "", "" }
func (e *testLocalEnv) SandboxHome() string     { return "" }
func (e *testLocalEnv) Persistent() bool        { return false }
func (e *testLocalEnv) SessionScoped() bool     { return false }
func (e *testLocalEnv) HostFiles() bool         { return true }
func (e *testLocalEnv) FetchFile(context.Context, string, string, int) error {
	return errors.New("not supported")
}
func (e *testLocalEnv) FetchRealpath(_ context.Context, remote string) string { return remote }

// wiredFull sets up an ACP registrant wired with approvals, terminal, and tools registries.
func wiredFull(t *testing.T) (*registrant, *client, *config.Config, *program, *approvals.Approvals, string) {
	t.Helper()
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_YOLO_MODE", "")
	t.Setenv("ROBOT_COMMAND", "")
	t.Setenv("ROBOT_ARGS", "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	hk := hooks.New(cfg)
	gate := approvals.New(cfg, &auxiliary.Auxiliary{}, hk)
	shells := terminal.New(cfg, hk)
	shells.Register(testLocalReg{})
	toolset := tools.New(cfg, hk)
	providers := provider.New(cfg)
	providers.Register(kinds{})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	settings := cfg.In("default")
	instance, err := providers.Add(settings, "robot", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	fake := &program{t: t, state: acp.SessionState{SessionID: "s-full"}, refuse: map[string]error{}}
	r := &registrant{config: settings, providers: &providers.Registry, tools: &toolset.Registry,
		approvals: gate, terminal: shells, start: fake.start}
	route := provider.Route{Provider: instance.ID, Spec: "robot", Model: "robot", Mode: provider.ModeACP}
	made, err := r.Factories()[provider.ModeACP](route)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		shells.Close()
		cfg.Close()
	})
	return r, made.(*client), settings, fake, gate, home
}

// TestPermissionsWriteApprovalAndTerminals verifies ACP permission routing through internal/approvals,
// approval-gated fs/write_text_file, terminal capability advertisement, and the full terminal/* lifecycle and guards.
func TestPermissionsWriteApprovalAndTerminals(t *testing.T) {
	r, c, cfg, fake, gate, home := wiredFull(t)
	if err := cfg.Set(toolsconfig.EditApproval, toolsconfig.EditsAsk); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(approvalsconfig.Mode, approvalsconfig.Manual); err != nil {
		t.Fatal(err)
	}

	const sessID = "acp-test-session"
	var promptMu sync.Mutex
	var seen []approvals.Prompt
	decide := func(p approvals.Prompt) string {
		promptMu.Lock()
		seen = append(seen, p)
		promptMu.Unlock()
		switch {
		case strings.Contains(p.Description, "Fetch release notes"):
			return approvals.Always
		case strings.Contains(p.Description, "Delete old.log"):
			return approvals.Deny
		case strings.Contains(p.Command, "rm -rf"):
			return approvals.Deny
		case strings.Contains(p.Description, "denied.txt"):
			return approvals.Deny
		default:
			return approvals.Once
		}
	}

	wake := make(chan struct{}, 32)
	stopWatch := make(chan struct{})
	gate.Watch(sessID, func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	go func() {
		for {
			select {
			case <-stopWatch:
				return
			case <-wake:
				for _, p := range gate.Pending(sessID) {
					gate.Resolve(sessID, approvals.Answer{ID: p.ID, Choice: decide(p)})
				}
			}
		}
	}()
	t.Cleanup(func() {
		close(stopWatch)
		gate.Unwatch(sessID, "test ended")
	})

	var (
		editOutcome   acp.RequestPermissionResponse
		alwaysOutcome acp.RequestPermissionResponse
		denyOutcome   acp.RequestPermissionResponse
		execOutcome   acp.RequestPermissionResponse
		writeOK       error
		writeDenied   error
		termOut       acp.TerminalOutputResponse
		termWait      acp.TerminalExitStatus
		afterRelease  error
		killedWait    acp.TerminalExitStatus
		escapedErr    error
		envBlockedErr error
		dangerTermErr error
	)

	fake.answer = func(p *program, session string) (acp.PromptResponse, error) {
		ctx := context.Background()
		editTitle := "Update README.md"
		oldText := "old\n"
		if err := p.conn.Call(ctx, acp.MethodSessionRequestPermission, acp.RequestPermissionRequest{
			SessionID: session,
			ToolCall: acp.ToolCallUpdate{
				ToolCallID: "tc-edit",
				Kind:       acp.KindEdit,
				Title:      &editTitle,
				Content:    []acp.ToolCallContent{{Diff: &acp.Diff{Path: filepath.Join(home, "README.md"), OldText: &oldText, NewText: "new\n"}}},
			},
			Options: []acp.PermissionOption{
				{OptionID: "opt-once", Name: "Allow once", Kind: acp.AllowOnce},
				{OptionID: "opt-always", Name: "Always allow", Kind: acp.AllowAlways},
				{OptionID: "opt-reject", Name: "Reject", Kind: acp.RejectOnce},
			},
		}, &editOutcome); err != nil {
			t.Errorf("edit permission call failed: %v", err)
		}

		fetchTitle := "Fetch release notes"
		if err := p.conn.Call(ctx, acp.MethodSessionRequestPermission, acp.RequestPermissionRequest{
			SessionID: session,
			ToolCall:  acp.ToolCallUpdate{ToolCallID: "tc-fetch", Kind: acp.KindFetch, Title: &fetchTitle, RawInput: map[string]any{"url": "https://example.com"}},
			Options: []acp.PermissionOption{
				{OptionID: "opt-once", Name: "Allow once", Kind: acp.AllowOnce},
				{OptionID: "opt-always", Name: "Always allow", Kind: acp.AllowAlways},
				{OptionID: "opt-reject", Name: "Reject", Kind: acp.RejectOnce},
			},
		}, &alwaysOutcome); err != nil {
			t.Errorf("fetch permission call failed: %v", err)
		}

		deleteTitle := "Delete old.log"
		if err := p.conn.Call(ctx, acp.MethodSessionRequestPermission, acp.RequestPermissionRequest{
			SessionID: session,
			ToolCall:  acp.ToolCallUpdate{ToolCallID: "tc-del", Kind: acp.KindDelete, Title: &deleteTitle},
			Options: []acp.PermissionOption{
				{OptionID: "opt-once", Name: "Allow once", Kind: acp.AllowOnce},
				{OptionID: "opt-reject", Name: "Reject", Kind: acp.RejectOnce},
			},
		}, &denyOutcome); err != nil {
			t.Errorf("delete permission call failed: %v", err)
		}

		execTitle := "Clean temp folder"
		if err := p.conn.Call(ctx, acp.MethodSessionRequestPermission, acp.RequestPermissionRequest{
			SessionID: session,
			ToolCall:  acp.ToolCallUpdate{ToolCallID: "tc-exec", Kind: acp.KindExecute, Title: &execTitle, RawInput: map[string]any{"command": "rm -rf ./tmp-dir"}},
			Options: []acp.PermissionOption{
				{OptionID: "opt-once", Name: "Allow once", Kind: acp.AllowOnce},
				{OptionID: "opt-reject", Name: "Reject", Kind: acp.RejectOnce},
			},
		}, &execOutcome); err != nil {
			t.Errorf("execute permission call failed: %v", err)
		}

		writeOK = p.conn.Call(ctx, acp.MethodFSWriteTextFile, acp.WriteTextFileRequest{
			SessionID: session,
			Path:      filepath.Join(home, "approved.txt"),
			Content:   "approved content",
		}, nil)
		writeDenied = p.conn.Call(ctx, acp.MethodFSWriteTextFile, acp.WriteTextFileRequest{
			SessionID: session,
			Path:      filepath.Join(home, "denied.txt"),
			Content:   "blocked content",
		}, nil)

		// Terminal lifecycle: create with env and OutputByteLimit, wait_for_exit, output, release.
		limit := 10
		var created acp.CreateTerminalResponse
		if err := p.conn.Call(ctx, acp.MethodTerminalCreate, acp.CreateTerminalRequest{
			SessionID:       session,
			Command:         "sh",
			Args:            []string{"-c", `printf 'prefix-%s-tail' "$GREETING"`},
			Cwd:             home,
			Env:             []acp.Named{{Name: "GREETING", Value: "hello"}},
			OutputByteLimit: &limit,
		}, &created); err != nil {
			t.Errorf("terminal/create failed: %v", err)
		} else {
			if err := p.conn.Call(ctx, acp.MethodTerminalWaitForExit, acp.TerminalRequest{SessionID: session, TerminalID: created.TerminalID}, &termWait); err != nil {
				t.Errorf("terminal/wait_for_exit failed: %v", err)
			}
			if err := p.conn.Call(ctx, acp.MethodTerminalOutput, acp.TerminalRequest{SessionID: session, TerminalID: created.TerminalID}, &termOut); err != nil {
				t.Errorf("terminal/output failed: %v", err)
			}
			if err := p.conn.Call(ctx, acp.MethodTerminalRelease, acp.TerminalRequest{SessionID: session, TerminalID: created.TerminalID}, nil); err != nil {
				t.Errorf("terminal/release failed: %v", err)
			}
			afterRelease = p.conn.Call(ctx, acp.MethodTerminalOutput, acp.TerminalRequest{SessionID: session, TerminalID: created.TerminalID}, nil)
		}

		// Terminal kill + wait_for_exit + release.
		var sleeping acp.CreateTerminalResponse
		if err := p.conn.Call(ctx, acp.MethodTerminalCreate, acp.CreateTerminalRequest{
			SessionID: session,
			Command:   "sleep 30",
			Cwd:       home,
		}, &sleeping); err != nil {
			t.Errorf("terminal/create (sleep) failed: %v", err)
		} else {
			if err := p.conn.Call(ctx, acp.MethodTerminalKill, acp.TerminalRequest{SessionID: session, TerminalID: sleeping.TerminalID}, nil); err != nil {
				t.Errorf("terminal/kill failed: %v", err)
			}
			if err := p.conn.Call(ctx, acp.MethodTerminalWaitForExit, acp.TerminalRequest{SessionID: session, TerminalID: sleeping.TerminalID}, &killedWait); err != nil {
				t.Errorf("terminal/wait_for_exit (killed) failed: %v", err)
			}
			if err := p.conn.Call(ctx, acp.MethodTerminalRelease, acp.TerminalRequest{SessionID: session, TerminalID: sleeping.TerminalID}, nil); err != nil {
				t.Errorf("terminal/release (killed) failed: %v", err)
			}
		}

		// Terminal guards: cwd escape, internal env override, and dangerous command refused via approvals.
		escapedErr = p.conn.Call(ctx, acp.MethodTerminalCreate, acp.CreateTerminalRequest{
			SessionID: session,
			Command:   "pwd",
			Cwd:       filepath.Dir(home),
		}, nil)
		envBlockedErr = p.conn.Call(ctx, acp.MethodTerminalCreate, acp.CreateTerminalRequest{
			SessionID: session,
			Command:   "env",
			Cwd:       home,
			Env:       []acp.Named{{Name: "ICEBATH_YOLO_MODE", Value: "1"}},
		}, nil)
		dangerTermErr = p.conn.Call(ctx, acp.MethodTerminalCreate, acp.CreateTerminalRequest{
			SessionID: session,
			Command:   "rm -rf ./tmp-dir",
			Cwd:       home,
		}, nil)

		if got := selectPermissionOption([]acp.PermissionOption{
			{OptionID: "opt-once", Kind: acp.AllowOnce},
			{OptionID: "opt-reject", Kind: acp.RejectOnce},
		}, false, false, true); !got.Cancelled || got.OptionID != "" {
			t.Errorf("canceled permission outcome = %+v, want Cancelled=true", got)
		}

		p.says(session, "All checked.", false)
		return acp.PromptResponse{StopReason: acp.StopEndTurn}, nil
	}

	resp, err := c.Stream(t.Context(), &provider.Request{
		Config:    cfg,
		SessionID: sessID,
		Source:    "tui",
		Messages:  []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Test ACP capabilities"}},
	}, nil)
	if err != nil || resp.Message.GetText() != "All checked." {
		t.Fatalf("Stream returned resp=%+v err=%v", resp, err)
	}

	// Verify capabilities advertised during Stream vs model List.
	if len(fake.hello) != 1 || !fake.hello[0].ClientCapabilities.Terminal || !fake.hello[0].ClientCapabilities.FS.WriteTextFile {
		t.Errorf("Stream initialize capabilities = %+v, want Terminal=true and WriteTextFile=true", fake.hello[0].ClientCapabilities)
	}
	fake.state.Models = &acp.SessionModelState{AvailableModels: []acp.ModelInfo{{ModelID: "m1"}}}
	r.List(t.Context(), &models.Env{Config: cfg, Route: c.route})
	if last := fake.hello[len(fake.hello)-1]; last.ClientCapabilities.Terminal || last.ClientCapabilities.FS.WriteTextFile {
		t.Errorf("List exposed capabilities: %+v", last.ClientCapabilities)
	}

	// Verify permission option mapping.
	if editOutcome.Outcome.OptionID != "opt-once" || editOutcome.Outcome.Cancelled {
		t.Errorf("edit permission outcome = %+v, want opt-once", editOutcome.Outcome)
	}
	if alwaysOutcome.Outcome.OptionID != "opt-always" || alwaysOutcome.Outcome.Cancelled {
		t.Errorf("fetch permission outcome = %+v, want opt-always", alwaysOutcome.Outcome)
	}
	if denyOutcome.Outcome.OptionID != "opt-reject" || denyOutcome.Outcome.Cancelled {
		t.Errorf("delete permission outcome = %+v, want opt-reject", denyOutcome.Outcome)
	}
	if execOutcome.Outcome.OptionID != "opt-reject" || execOutcome.Outcome.Cancelled {
		t.Errorf("dangerous execute permission outcome = %+v, want opt-reject", execOutcome.Outcome)
	}

	// Verify approval-gated fs/write_text_file.
	if writeOK != nil {
		t.Errorf("approved fs/write_text_file failed: %v", writeOK)
	}
	if data, err := os.ReadFile(filepath.Join(home, "approved.txt")); err != nil || string(data) != "approved content" {
		t.Errorf("approved.txt content = %q (%v), want approved content", data, err)
	}
	if writeDenied == nil {
		t.Error("denied fs/write_text_file succeeded, want error")
	}
	if _, err := os.Stat(filepath.Join(home, "denied.txt")); err == nil {
		t.Error("denied.txt was created despite user denial")
	}

	// Verify terminal output, byte-limit front truncation, exit status, kill signal, and release.
	if termWait.ExitCode == nil || *termWait.ExitCode != 0 || termWait.Signal != nil {
		t.Errorf("terminal wait_for_exit = %+v, want exitCode=0", termWait)
	}
	if termOut.Output != "hello-tail" || !termOut.Truncated || termOut.ExitStatus == nil || termOut.ExitStatus.ExitCode == nil || *termOut.ExitStatus.ExitCode != 0 {
		t.Errorf("terminal output = %+v, want output=hello-tail truncated=true exitCode=0", termOut)
	}
	if released, ok := errors.AsType[*acp.Error](afterRelease); !ok || released.Code != acp.CodeResourceNotFound {
		t.Errorf("terminal/output after release = %v, want CodeResourceNotFound", afterRelease)
	}
	if killedWait.Signal == nil || *killedWait.Signal != "SIGTERM" {
		t.Errorf("killed terminal wait_for_exit = %+v, want signal SIGTERM", killedWait)
	}

	// Verify terminal guards consulted approvals and blocked escapes/env overrides.
	if escaped, ok := errors.AsType[*acp.Error](escapedErr); !ok || escaped.Code != acp.CodeInvalidParams {
		t.Errorf("escaped cwd error = %v, want CodeInvalidParams", escapedErr)
	}
	if envErr, ok := errors.AsType[*acp.Error](envBlockedErr); !ok || envErr.Code != acp.CodeInvalidParams {
		t.Errorf("ICEBATH_ env error = %v, want CodeInvalidParams", envBlockedErr)
	}
	if dangerErr, ok := errors.AsType[*acp.Error](dangerTermErr); !ok || dangerErr.Code != acp.CodeInvalidParams {
		t.Errorf("dangerous terminal command error = %v, want CodeInvalidParams", dangerTermErr)
	}

	promptMu.Lock()
	promptCount := len(seen)
	promptMu.Unlock()
	// 4 permission requests + 2 file writes (approved + denied) + 1 dangerous terminal/create = 7 approval consultations.
	if promptCount < 7 {
		t.Errorf("approvals consulted %d times, want at least 7", promptCount)
	}
}
