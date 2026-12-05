package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A kind of provider of the test's own that runs a program: sh stands in for the program, as it is on every computer the tests run on
type kinds struct{}

func (kinds) Specs() []provider.Spec {
	return []provider.Spec{{Name: "robot", DisplayName: "Robot", BaseURL: "acp://robot", Mode: provider.ModeACP, Auth: provider.AuthOAuth,
		ProcessCommand: "sh", ProcessArgs: []string{"--stdio"},
		ProcessCommandEnvVars: []string{"ROBOT_COMMAND"}, ProcessArgsEnvVar: "ROBOT_ARGS",
		AccountCard: map[string]string{"cli_command": "robot login", "install": "npm install -g robot"}}}
}

// A program of the test's own, which speaks the protocol from the agent's side over the streams a started program would have
type program struct {
	t    *testing.T
	conn *acp.Conn
	mu   sync.Mutex
	// What it was started with and asked
	launched []launch
	hello    []acp.InitializeRequest
	made     []acp.SessionRequest
	prompts  []string
	picked   []string
	stopped  []string
	// The session it makes, the failures it answers methods with, and what it does for a prompt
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

// Writes a piece of the reply, or of what it thinks
func (p *program) says(session, text string, thinking bool) {
	chunk := &acp.MessageChunk{Content: acp.TextBlock(text)}
	update := acp.SessionUpdate{AgentMessage: chunk}
	if thinking {
		update = acp.SessionUpdate{AgentThought: chunk}
	}
	if err := p.conn.Notify(acp.MethodSessionUpdate, acp.SessionNotification{SessionID: session, Update: update}); err != nil {
		p.t.Errorf("the program could not write: %v", err)
	}
}

// The start of the program in place of a real one: the streams are pipes, and the program answers on them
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
		// A program that ends at once, having said why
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

// A transport over a profile that has the test's kind of provider, with the test's program in place of a real one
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
	// The reply is the text the program wrote without the call in it, the call as one the agent runs, and what the program thought
	message := response.Message
	if message.GetText() != "The disk is nearly full." || message.GetReasoning() != "Let me see." || response.FinishReason != "tool_calls" ||
		len(message.GetToolCalls()) != 1 || message.GetToolCalls()[0].GetId() != "c1" || message.GetToolCalls()[0].GetName() != "terminal" ||
		message.GetToolCalls()[0].GetArguments() != `{"command":"df"}` {
		t.Errorf("the reply is %+v, ended as %q", message, response.FinishReason)
	}
	if used := response.Usage; used == nil || used.Input != 26 || used.CacheRead != 4 || used.Output != 9 {
		t.Errorf("the reply used %+v", response.Usage)
	}
	// What was told on as it came holds nothing of the call
	if told := strings.Join(heard, " | "); told != "reasoning_delta Let me see. | text_delta The disk is  | text_delta nearly full. " {
		t.Errorf("the reply was told on as %q", told)
	}
	// The program ran in the home folder with the variables of the profile, was told who asks, and was set to the model asked for
	if len(fake.launched) != 1 || !strings.HasSuffix(fake.launched[0].command, "/sh") || strings.Join(fake.launched[0].args, " ") != "--stdio" ||
		fake.launched[0].dir != home || fake.launched[0].env["HOME"] != home {
		t.Errorf("the program was started as %+v", fake.launched)
	}
	if len(fake.hello) != 1 || fake.hello[0].ProtocolVersion != acp.ProtocolVersion || fake.hello[0].ClientInfo.Name != "icebath" ||
		!fake.hello[0].ClientCapabilities.FS.ReadTextFile || len(fake.made) != 1 || fake.made[0].Cwd != home || fake.made[0].MCPServers == nil {
		t.Errorf("the program was greeted with %+v and asked for a session with %+v", fake.hello, fake.made)
	}
	if strings.Join(fake.picked, ",") != "model large" {
		t.Errorf("the program was set to %q", fake.picked)
	}
	// The one prompt carries how to answer, the tools on offer, and everything said so far, calls and their results among it
	asked := fake.prompts[0]
	for _, part := range []string{"You are being used as the active ACP agent backend for icebath.", "Available tools (OpenAI function schema).",
		`[{"description":"Run a command","name":"terminal","parameters":{"type":"object"}}]`, "Conversation transcript:\n\nSystem:\nBe brief.\n\nUser:\nHow full is the disk?",
		`Assistant:` + "\n" + `<tool_call>{"function":{"arguments":"{\"command\":\"ls\"}","name":"terminal"},"id":"c0","type":"function"}</tool_call>`,
		"Tool (result of terminal, call c0):\nbin etc", "Continue the conversation from the latest user request."} {
		if !strings.Contains(asked, part) {
			t.Errorf("the prompt holds no %q:\n%s", part, asked)
		}
	}
	if !strings.HasSuffix(asked, "Continue the conversation from the latest user request.") {
		t.Errorf("the prompt ends otherwise:\n%s", asked)
	}
	// A reply with no call is told on whole, a model the program does not offer leaves it at its own, and the program's own name asks
	// for no model at all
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
		t.Errorf("the reply cut short is %+v, %v, after picking %q", response, err, fake.picked)
	}
	if told := strings.Join(heard, " | "); !strings.Contains(told, "status Robot could not be set to the model closed") ||
		!strings.Contains(told, "it offers small and large") || !strings.HasSuffix(told, "text_delta It is  | text_delta <tool") {
		t.Errorf("the reply cut short was told on as %q", told)
	}
	c.route.Model = "robot"
	if _, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}, nil); err != nil ||
		len(fake.picked) != 0 {
		t.Errorf("a request for the program's own model gave %v, picking %q", err, fake.picked)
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
		t.Errorf("the program was set to %q", fake.picked)
	}
	// The program offers the option's values as models, minus disabled values, read from a session without file access: each a chat model
	// in the program's order, the option's value the default
	offered, ok := r.List(context.Background(), &models.Env{Config: cfg, Route: c.route})
	var ids []string
	for _, row := range offered {
		ids = append(ids, row.ID)
		if row.Kind != "chat" || row.Default != (row.ID == "small") || row.Rank != len(ids) {
			t.Errorf("the program lists %+v", row)
		}
	}
	slices.Sort(ids)
	if !ok || strings.Join(ids, ",") != "large,small" {
		t.Errorf("the program offers %q, %v", ids, ok)
	}
	if last := fake.hello[len(fake.hello)-1]; last.ClientCapabilities.FS.ReadTextFile || last.ClientCapabilities.FS.WriteTextFile {
		t.Errorf("a session that lists models was offered files: %+v", last.ClientCapabilities.FS)
	}
	// A route of another kind is none this transport lists the models of, and a program that offers none lists none
	if _, ok := r.List(context.Background(), &models.Env{Config: cfg, Route: provider.Route{Provider: c.route.Provider,
		Mode: provider.ModeChatCompletions}}); ok {
		t.Error("the models of a route of another kind were listed")
	}
	fake.state = acp.SessionState{SessionID: "s-2"}
	if offered, ok := r.List(context.Background(), &models.Env{Config: cfg, Route: c.route}); ok || len(offered) != 0 {
		t.Errorf("a program that offers no models lists %v", offered)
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
		t.Fatalf("the reply is %+v, %v", response, err)
	}
	want := []string{"fs/read_text_file: ok", "one\ntwo\nthree\nfour\n", "fs/read_text_file: ok", "two\nthree\n", "fs/read_text_file: ok", "",
		"fs/read_text_file: Invalid params: The path " + outside + " is outside the folder of the session, " + home + ".",
		"fs/read_text_file: Invalid params: The path " + outside + " is outside the folder of the session, " + home + ".",
		"fs/read_text_file: Invalid params: The path of a file must be a full path.", "fs/write_text_file: ok",
		"fs/write_text_file: Invalid params: The path " + filepath.Join(filepath.Dir(home), "escaped.txt") + " is outside the folder of the session, " + home + ".",
		"session/request_permission: ok", "permission cancelled: yes", "terminal/create: Method not found"}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("the program was answered\n%q\nwant\n%q", got, want)
	}
	if written, err := os.ReadFile(filepath.Join(home, "made", "out.txt")); err != nil || string(written) != "written" {
		t.Errorf("the file the program wrote holds %q, %v", written, err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(home), "escaped.txt")); err == nil {
		t.Error("the program wrote outside the folder of the session")
	}
}

func TestAProgramThatDoesNotAnswer(t *testing.T) {
	r, c, cfg, fake, _ := wired(t)
	request := &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}
	failure := func(err error) *provider.APIError {
		t.Helper()
		failed, ok := errors.AsType[*provider.APIError](err)
		if !ok {
			t.Fatalf("the request failed with %v, which says nothing of the provider", err)
		}
		return failed
	}
	// A program that is not signed in says so, and the user is told how to sign in
	fake.refuse[acp.MethodSessionNew] = acp.AuthRequired("no token")
	_, err := c.Stream(context.Background(), request, nil)
	if failed := failure(err); failed.Kind != provider.ErrAuth || failed.Error() != "Robot is not signed in. Run robot login in a terminal to sign in, then send the message again." {
		t.Errorf("a program that is not signed in gave %q of kind %s", failed.Error(), failed.Kind)
	}
	fake.refuse = map[string]error{acp.MethodSessionPrompt: acp.InternalError("the model is down")}
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); failed.Kind != provider.ErrServer || failed.Error() != "Robot refused session/prompt: Internal error: the model is down." {
		t.Errorf("a program that refuses the prompt gave %q", failed.Error())
	}
	// One that ends before it answers is told with what it wrote last, and the retired GitHub extension is named for what it is
	fake.refuse = map[string]error{}
	fake.dies = "fatal: no such subcommand"
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); !strings.HasPrefix(failed.Error(), "Robot ended before it answered initialize. The program said: fatal: no such subcommand") {
		t.Errorf("a program that ended early gave %q", failed.Error())
	}
	fake.dies = "The gh-copilot extension has been deprecated"
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); !strings.Contains(failed.Error(), "npm install -g @github/copilot") || failed.Kind != provider.ErrInvalidRequest {
		t.Errorf("the retired extension gave %q", failed.Error())
	}
	// A request given up tells the program to stop, and one the program takes too long for says so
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
		t.Errorf("a request given up gave %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		fake.mu.Lock()
		told := strings.Join(fake.stopped, ",")
		fake.mu.Unlock()
		if strings.Contains(told, acp.MethodSessionCancel) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the program was told %q, never to stop", told)
		}
	}
	fake.answer = func(p *program, session string) (acp.PromptResponse, error) {
		time.Sleep(time.Second)
		return acp.PromptResponse{}, nil
	}
	late := *request
	late.Deadline = time.Now().Add(100 * time.Millisecond)
	_, err = c.Stream(context.Background(), &late, nil)
	if failed := failure(err); failed.Kind != provider.ErrNetwork || failed.Error() != "Robot did not answer session/prompt in time." {
		t.Errorf("a program that takes too long gave %q", failed.Error())
	}
	// A program that is not on this computer is said to be missing, with what to install and where to name it, and the provider is
	// not ready until it is there
	t.Setenv("ROBOT_COMMAND", "no-such-robot-program")
	before := fake.starts
	_, err = c.Stream(context.Background(), request, nil)
	if failed := failure(err); failed.Error() != "Robot could not be started: there is no program named no-such-robot-program on this computer. "+
		"Install it with npm install -g robot, or set ROBOT_COMMAND to where it is." || fake.starts != before {
		t.Errorf("a missing program gave %q after %d starts", failed.Error(), fake.starts-before)
	}
	instance, _ := r.providers.Instance(cfg, c.route.Provider)
	outside := credentials.Account{Provider: instance, Fields: instance.Settings}
	if _, ok := r.Credential(outside); ok {
		t.Error("a provider whose program is missing is ready")
	}
	if why, ok := r.Why(outside); !ok || why != "There is no program named no-such-robot-program on this computer. Install it with npm install -g robot, "+
		"or set ROBOT_COMMAND to where it is." {
		t.Errorf("a provider whose program is missing says %q", why)
	}
	t.Setenv("ROBOT_COMMAND", "")
	if found, ok := r.Credential(outside); !ok || !strings.HasSuffix(found.Source, "/sh") || found.Origin != credentials.External {
		t.Errorf("a provider whose program is there has %+v, %v", found, ok)
	}
	// The variables of the kind name another program and other arguments, split the way a shell splits them
	t.Setenv("ROBOT_ARGS", `--stdio --name "big robot"`)
	command, args, err := instance.Launch(cfg.LookupEnv)
	if err != nil || command != "sh" || strings.Join(args, "|") != "--stdio|--name|big robot" {
		t.Errorf("the program is launched as %q %q, %v", command, args, err)
	}
	t.Setenv("ROBOT_ARGS", `--name "unclosed`)
	if _, _, err := instance.Launch(cfg.LookupEnv); err == nil {
		t.Error("arguments nobody can split were taken")
	}
}

func TestProgramsThatDoNotSpeakTheProtocol(t *testing.T) {
	r, c, cfg, fake, home := wired(t)
	// A program whose help names no --acp option is not started with one, and one whose help names it is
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
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || !strings.Contains(failed.Error(), "names no --acp option") || fake.starts != 0 {
		t.Errorf("a program that names no --acp option gave %v after %d starts", err, fake.starts)
	}
	t.Setenv("ROBOT_COMMAND", script("newrobot", "Usage: robot [--acp] [--stdio]"))
	if _, err := c.Stream(context.Background(), &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}, nil); err != nil ||
		fake.starts != 1 {
		t.Errorf("a program that names the option gave %v after %d starts", err, fake.starts)
	}
	if _, asked := r.probed.Load(filepath.Join(home, "newrobot")); !asked {
		t.Error("what the help of the program said was not kept")
	}
}

func TestRoutesThatNameWhatAnswers(t *testing.T) {
	r, c, cfg, fake, _ := wired(t)
	request := &provider.Request{Config: cfg, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}
	// A route that names its own program runs that with its own arguments, whatever provider it is of, such as the route a subagent
	// is given
	own := &client{r: r, route: provider.Route{Provider: "acp", Spec: "acp", Mode: provider.ModeACP, Command: "sh", Args: []string{"-s", "--"}}}
	if _, err := own.Stream(context.Background(), request, nil); err != nil {
		t.Fatal(err)
	}
	if last := fake.launched[len(fake.launched)-1]; !strings.HasSuffix(last.command, "/sh") || strings.Join(last.args, " ") != "-s --" {
		t.Errorf("a route that names its program started %+v", last)
	}
	// A route to a kind by its name, with no provider of the kind added to the profile, runs what the kind says
	kind := &client{r: r, route: provider.Route{Provider: "robot", Spec: "robot", Mode: provider.ModeACP}}
	if _, err := r.providers.Remove(context.Background(), cfg, c.route.Provider); err != nil {
		t.Fatal(err)
	}
	if _, err := kind.Stream(context.Background(), request, nil); err != nil {
		t.Fatal(err)
	}
	if last := fake.launched[len(fake.launched)-1]; !strings.HasSuffix(last.command, "/sh") || strings.Join(last.args, " ") != "--stdio" {
		t.Errorf("a route to a kind by its name started %+v", last)
	}
	// A route to nothing the profile knows says so
	lost := &client{r: r, route: provider.Route{Provider: "gone", Spec: "gone", Mode: provider.ModeACP}}
	if _, err := lost.Stream(context.Background(), request, nil); err == nil || !strings.Contains(err.Error(), "has no provider named gone") {
		t.Errorf("a route to a provider that is gone gave %v", err)
	}
}

func TestAProgramOfThisComputerIsStartedAndEnded(t *testing.T) {
	r, c, cfg, _, home := wired(t)
	// The start of a real program, with a shell script as the program: it answers what it is asked line by line, as a program that
	// speaks the protocol does. Each program started is kept, to see it end
	var programs []*process
	r.start = func(ctx context.Context, l launch) (*process, error) {
		p, err := start(ctx, l)
		if err == nil {
			programs = append(programs, p)
		}
		return p, err
	}
	// Whether the program started last ended within the wait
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
		t.Fatalf("the program answered %+v, %v", response, err)
	}
	// The program ran in the folder of the session with the arguments of the kind, and was ended once it had answered
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		logged, _ := os.ReadFile(filepath.Join(home, "robot.log"))
		if string(logged) == "started in "+home+" with --stdio\nended\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the program logged %q", logged)
		}
	}
	// One that ends at once is told with the last it wrote to its standard error
	t.Setenv("ROBOT_COMMAND", script("broken", "echo 'first line' >&2\necho 'robot: no license found' >&2\nexit 3\n"))
	_, err = c.Stream(context.Background(), request, nil)
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || failed.Error() != "Robot ended before it answered initialize. The program said: "+
		"first line\nrobot: no license found." {
		t.Errorf("a program that ends at once gave %v", err)
	}
	t.Setenv("ROBOT_COMMAND", script("silent", "exit 4\n"))
	_, err = c.Stream(context.Background(), request, nil)
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || failed.Error() != "Robot ended before it answered initialize. The program said: exit code 4." {
		t.Errorf("a program that ends with nothing said gave %v", err)
	}
	// One that never answers and ignores being asked to end is killed
	t.Setenv("ROBOT_COMMAND", script("stubborn", "trap '' TERM\nwhile :; do sleep 1; done\n"))
	late := *request
	late.Deadline = time.Now().Add(300 * time.Millisecond)
	began := time.Now()
	_, err = c.Stream(context.Background(), &late, nil)
	if failed, ok := errors.AsType[*provider.APIError](err); !ok || failed.Kind != provider.ErrNetwork || time.Since(began) > 10*time.Second {
		t.Errorf("a program that never answers gave %v after %s", err, time.Since(began))
	}
	// The answer did not wait for the program to go, and the program is gone once the time it is given to end is over
	if !ended(closeGrace + endGrace + 10*time.Second) {
		t.Fatal("a program that ignores being asked to end still runs after the time it is given")
	}
	// One still being given time to end as icebath goes is killed at once, so it does not outlive icebath
	late.Deadline = time.Now().Add(300 * time.Millisecond)
	if _, err = c.Stream(context.Background(), &late, nil); err == nil {
		t.Fatal("a program that never answers answered")
	}
	began = time.Now()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	// Left to the time it is given, it would run on until that time is over
	if gone := ended(time.Second); !gone || time.Since(began) >= endGrace {
		t.Errorf("a program still ending as icebath closed was gone: %v, %s later, want it killed at once", gone, time.Since(began))
	}
	left := -1
	for deadline := time.Now().Add(5 * time.Second); left != 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		r.running.mu.Lock()
		left = len(r.running.held)
		r.running.mu.Unlock()
	}
	if left != 0 {
		t.Errorf("%d programs are still kept as running after all of them ended", left)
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
			t.Errorf("%q came to %q, want %q", reply, got, want)
		}
	}
	for reply, want := range map[string]int{"Hello": 5, "Hello <": 6, "Hello <tool": 6, "Hello <tool_call>{": 6, "<tool_cal": 0, "a < b": 5, "x <tool_calx": 12} {
		if got := shown(reply); got != want {
			t.Errorf("%d characters of %q are shown, want %d", got, reply, want)
		}
	}
}
