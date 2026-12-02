package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// An end of the test's own: what it was asked and told, and how it answers
type end struct {
	mu       sync.Mutex
	notified []string
	// Closed once the request named wait was told to stop
	stopped chan struct{}
	conn    *Conn
}

func (e *end) Request(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case "echo":
		var held map[string]any
		json.Unmarshal(params, &held)
		return held, nil
	case "nothing":
		return nil, nil
	case "refuse":
		return nil, InvalidParams("no such thing")
	case "break":
		return nil, errors.New("it broke")
	case "wait":
		<-ctx.Done()
		close(e.stopped)
		return nil, ctx.Err()
	case "ask back":
		// A request is answered by asking the other end in turn
		var got map[string]any
		if err := e.conn.Call(ctx, "echo", map[string]any{"from": "the handler"}, &got); err != nil {
			return nil, err
		}
		return got, nil
	}
	return nil, MethodNotFound(method)
}

func (e *end) Notification(_ context.Context, method string, params json.RawMessage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.notified = append(e.notified, method+" "+string(params))
}

func (e *end) told() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.notified...)
}

// Two ends joined by pipes, each served until the test is over
func joined(t *testing.T) (*Conn, *end, *Conn, *end) {
	t.Helper()
	hereReads, thereWrites := io.Pipe()
	thereReads, hereWrites := io.Pipe()
	here, there := &end{stopped: make(chan struct{})}, &end{stopped: make(chan struct{})}
	a, b := NewConn(hereReads, hereWrites, here), NewConn(thereReads, thereWrites, there)
	here.conn, there.conn = a, b
	ctx, cancel := context.WithCancel(context.Background())
	go a.Serve(ctx)
	go b.Serve(ctx)
	t.Cleanup(func() {
		cancel()
		hereWrites.Close()
		thereWrites.Close()
		<-a.Done()
		<-b.Done()
	})
	return a, here, b, there
}

func TestConversation(t *testing.T) {
	a, here, _, there := joined(t)
	ctx := context.Background()
	var got map[string]any
	if err := a.Call(ctx, "echo", map[string]any{"text": "<b>hi</b>"}, &got); err != nil || got["text"] != "<b>hi</b>" {
		t.Fatalf("an answer came as %v, %v", got, err)
	}
	// An answer of nothing is an empty object, and a failure comes as the failure it is
	var none map[string]any
	if err := a.Call(ctx, "nothing", nil, &none); err != nil || none == nil || len(none) != 0 {
		t.Errorf("an answer of nothing came as %v, %v", none, err)
	}
	err := a.Call(ctx, "refuse", nil, nil)
	if failed, ok := err.(*Error); !ok || failed.Code != CodeInvalidParams || failed.Error() != "Invalid params: no such thing" {
		t.Errorf("a refusal came as %v", err)
	}
	err = a.Call(ctx, "break", nil, nil)
	if failed, ok := err.(*Error); !ok || failed.Code != CodeInternalError || failed.Error() != "Internal error: it broke" {
		t.Errorf("a failure came as %v", err)
	}
	err = a.Call(ctx, "no such method", nil, nil)
	if failed, ok := err.(*Error); !ok || failed.Code != CodeMethodNotFound {
		t.Errorf("a method there is none of came as %v", err)
	}
	// Either end asks the other, also while it answers
	if err := a.Call(ctx, "ask back", nil, &got); err != nil || got["from"] != "the handler" {
		t.Errorf("an answer that asked back came as %v, %v", got, err)
	}
	_ = here

	// Notifications arrive in the order they were sent
	for i := range 50 {
		if err := a.Notify("step", map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); len(there.told()) < 50; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d notifications arrived", len(there.told()))
		}
	}
	for i, told := range there.told() {
		var held struct{ N int }
		json.Unmarshal([]byte(strings.TrimPrefix(told, "step ")), &held)
		if held.N != i {
			t.Fatalf("notification %d arrived as %q", i, told)
		}
	}

	// A request given up tells the other end, which stops answering it
	waiting, giveUp := context.WithCancel(ctx)
	failed := make(chan error, 1)
	go func() { failed <- a.Call(waiting, "wait", nil, nil) }()
	time.Sleep(50 * time.Millisecond)
	giveUp()
	if err := <-failed; !errors.Is(err, context.Canceled) {
		t.Errorf("a request given up gave %v", err)
	}
	select {
	case <-there.stopped:
	case <-time.After(5 * time.Second):
		t.Error("the other end kept answering a request that was given up")
	}
}

func TestConnectionEnds(t *testing.T) {
	a, _, b, _ := joined(t)
	failed := make(chan error, 1)
	go func() { failed <- a.Call(context.Background(), "wait", nil, nil) }()
	time.Sleep(50 * time.Millisecond)
	// Whatever waits for an answer fails once the connection is closed, and nothing more can be asked
	a.Close()
	if err := <-failed; !errors.Is(err, ErrClosed) {
		t.Errorf("a request on a closed connection gave %v", err)
	}
	if err := a.Call(context.Background(), "echo", nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("a request after the end gave %v", err)
	}
	_ = b
}

// What the other end writes is told as the protocol says when it is no message, or too long a one
func TestLinesThatAreNoMessages(t *testing.T) {
	reads, writes := io.Pipe()
	answersRead, answersWrite := io.Pipe()
	e := &end{stopped: make(chan struct{})}
	conn := NewConn(reads, answersWrite, e).Limit(200)
	e.conn = conn
	go conn.Serve(context.Background())
	answers := bufio.NewReader(answersRead)
	next := func() map[string]any {
		t.Helper()
		type read struct {
			line []byte
			err  error
		}
		came := make(chan read, 1)
		go func() {
			line, err := answers.ReadBytes('\n')
			came <- read{line, err}
		}()
		var line []byte
		select {
		case got := <-came:
			if got.err != nil {
				t.Fatal(got.err)
			}
			line = got.line
		case <-time.After(10 * time.Second):
			t.Fatal("the connection wrote nothing more")
		}
		var got map[string]any
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatalf("the connection wrote %q", line)
		}
		return got
	}
	go func() {
		io.WriteString(writes, "this is no JSON\n")
		io.WriteString(writes, `{"jsonrpc":"2.0","id":"q1","method":"echo","params":{"padding":"`+strings.Repeat("x", 400)+`"}}`+"\n")
		io.WriteString(writes, "\n")
		io.WriteString(writes, `{"jsonrpc":"2.0","id":"q2","method":"echo","params":{"ok":true}}`+"\r\n")
		// The last line may come without its end
		io.WriteString(writes, `{"jsonrpc":"2.0","id":7,"method":"echo","params":{"last":1}}`)
		writes.Close()
	}()
	if got := next(); got["id"] != nil || got["error"].(map[string]any)["code"] != float64(CodeParseError) {
		t.Errorf("a line that is no JSON was answered %v", got)
	}
	if got := next(); got["id"] != "q1" || got["error"].(map[string]any)["code"] != float64(CodeInvalidRequest) {
		t.Errorf("a line too long was answered %v", got)
	}
	// The two requests are answered each on its own, so their answers come in either order
	answered := map[any]map[string]any{}
	for range 2 {
		got := next()
		answered[got["id"]] = got
	}
	if got := answered["q2"]; got == nil || got["result"].(map[string]any)["ok"] != true || got["jsonrpc"] != "2.0" {
		t.Errorf("a request with a string for its id was answered %v", answered)
	}
	if got := answered[float64(7)]; got == nil || got["result"].(map[string]any)["last"] != float64(1) {
		t.Errorf("a last line without its end was answered %v", answered)
	}
	select {
	case <-conn.Done():
	case <-time.After(5 * time.Second):
		t.Error("the connection went on after its stream ended")
	}
}

// The messages of the protocol travel in the shapes it gives them
func TestShapes(t *testing.T) {
	old := "was"
	title := "Reading main.go"
	line := 12
	for _, c := range []struct {
		value any
		want  string
	}{
		{TextBlock("hi"), `{"type":"text","text":"hi"}`},
		{TextBlock(""), `{"type":"text","text":""}`},
		{ContentBlock{Image: &MediaContent{Data: "QUJD", MimeType: "image/png"}}, `{"type":"image","data":"QUJD","mimeType":"image/png"}`},
		{ContentBlock{Audio: &MediaContent{Data: "QUJD", MimeType: "audio/wav"}}, `{"type":"audio","data":"QUJD","mimeType":"audio/wav"}`},
		{ContentBlock{Link: &ResourceLink{URI: "file:///a.go", Name: "a.go"}}, `{"type":"resource_link","uri":"file:///a.go","name":"a.go"}`},
		{ContentBlock{Resource: &EmbeddedResource{Resource: ResourceContents{URI: "file:///a.go", Text: &old}}},
			`{"type":"resource","resource":{"uri":"file:///a.go","text":"was"}}`},
		{ToolCallContent{Content: &ContentBlock{Text: &TextContent{Text: "done"}}}, `{"type":"content","content":{"type":"text","text":"done"}}`},
		{ToolCallContent{Diff: &Diff{Path: "/a.go", OldText: &old, NewText: "is"}}, `{"type":"diff","path":"/a.go","oldText":"was","newText":"is"}`},
		{ToolCallContent{Diff: &Diff{Path: "/new.go", NewText: "is"}}, `{"type":"diff","path":"/new.go","newText":"is"}`},
		{ToolCallContent{Terminal: &TerminalRef{TerminalID: "t1"}}, `{"type":"terminal","terminalId":"t1"}`},
		{SessionUpdate{AgentMessage: &MessageChunk{Content: TextBlock("hello")}},
			`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hello"}}`},
		{SessionUpdate{AgentThought: &MessageChunk{Content: TextBlock("hm")}}, `{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"hm"}}`},
		{SessionUpdate{UserMessage: &MessageChunk{Content: TextBlock("hi"), MessageID: "m1"}},
			`{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hi"},"messageId":"m1"}`},
		{SessionUpdate{ToolCall: &ToolCall{ToolCallID: "c1", Title: "Read main.go", Kind: KindRead, Status: ToolPending,
			Locations: []ToolCallLocation{{Path: "/main.go", Line: &line}}, RawInput: map[string]any{"path": "main.go"}}},
			`{"sessionUpdate":"tool_call","toolCallId":"c1","title":"Read main.go","kind":"read","status":"pending",` +
				`"locations":[{"path":"/main.go","line":12}],"rawInput":{"path":"main.go"}}`},
		{SessionUpdate{ToolCallUpdate: &ToolCallUpdate{ToolCallID: "c1", Title: &title, Status: ToolCompleted}},
			`{"sessionUpdate":"tool_call_update","toolCallId":"c1","title":"Reading main.go","status":"completed"}`},
		{SessionUpdate{Plan: &Plan{Entries: []PlanEntry{{Content: "Write it", Priority: PriorityMedium, Status: PlanPending}}}},
			`{"sessionUpdate":"plan","entries":[{"content":"Write it","priority":"medium","status":"pending"}]}`},
		{SessionUpdate{Commands: &AvailableCommands{AvailableCommands: []AvailableCommand{{Name: "model", Description: "Pick a model",
			Input: &CommandInput{Hint: "name"}}}}},
			`{"sessionUpdate":"available_commands_update","availableCommands":[{"name":"model","description":"Pick a model","input":{"hint":"name"}}]}`},
		{SessionUpdate{Mode: &CurrentMode{CurrentModeID: "default"}}, `{"sessionUpdate":"current_mode_update","currentModeId":"default"}`},
		{SessionUpdate{Info: &SessionInfoUpdate{Title: &title}}, `{"sessionUpdate":"session_info_update","title":"Reading main.go"}`},
		{SessionUpdate{Usage: &UsageUpdate{Size: 200000, Used: 1200, Cost: &Cost{Amount: 0.5, Currency: "USD"}}},
			`{"sessionUpdate":"usage_update","size":200000,"used":1200,"cost":{"amount":0.5,"currency":"USD"}}`},
		{PermissionOutcome{OptionID: "allow_once"}, `{"outcome":"selected","optionId":"allow_once"}`},
		{PermissionOutcome{Cancelled: true}, `{"outcome":"cancelled"}`},
		{SessionConfigOption{ID: "model", Name: "Model", Category: "model", Value: "a1", Choices: []ConfigChoice{{Value: "a1", Name: "A1"}}},
			`{"type":"select","id":"model","name":"Model","category":"model","currentValue":"a1","options":[{"value":"a1","name":"A1"}]}`},
		{SessionConfigOption{ID: "model", Name: "Model", Value: "a1", Groups: []ConfigGroup{{Group: "acme", Name: "Acme",
			Options: []ConfigChoice{{Value: "a1", Name: "A1"}}}}},
			`{"type":"select","id":"model","name":"Model","currentValue":"a1","options":[{"group":"acme","name":"Acme","options":[{"value":"a1","name":"A1"}]}]}`},
		{SessionConfigOption{ID: "yolo", Name: "Yolo", Boolean: true, On: true}, `{"type":"boolean","id":"yolo","name":"Yolo","currentValue":true}`},
		{SessionConfigOption{ID: "empty", Name: "Empty"}, `{"type":"select","id":"empty","name":"Empty","currentValue":"","options":[]}`},
	} {
		data, err := json.Marshal(c.value)
		if err != nil || string(data) != c.want {
			t.Errorf("%+v travels as %s, %v, want %s", c.value, data, err, c.want)
			continue
		}
		// What was written reads back as what it was
		var back any
		switch c.value.(type) {
		case ContentBlock:
			var held ContentBlock
			err, back = json.Unmarshal(data, &held), held
		case ToolCallContent:
			var held ToolCallContent
			err, back = json.Unmarshal(data, &held), held
		case SessionUpdate:
			var held SessionUpdate
			err, back = json.Unmarshal(data, &held), held
		case PermissionOutcome:
			var held PermissionOutcome
			err, back = json.Unmarshal(data, &held), held
		case SessionConfigOption:
			var held SessionConfigOption
			err, back = json.Unmarshal(data, &held), held
		}
		again, _ := json.Marshal(back)
		if err != nil || string(again) != c.want {
			t.Errorf("%s reads back as %s, %v", c.want, again, err)
		}
	}
	// What a later version of the protocol adds is kept as it came rather than refused
	var update SessionUpdate
	if err := json.Unmarshal([]byte(`{"sessionUpdate":"something_new","x":1}`), &update); err != nil || update.Other != "something_new" {
		t.Errorf("an update of a kind not known reads as %+v, %v", update, err)
	}
	if data, _ := json.Marshal(update); string(data) != `{"sessionUpdate":"something_new","x":1}` {
		t.Errorf("an update of a kind not known travels on as %s", data)
	}
	var block ContentBlock
	if err := json.Unmarshal([]byte(`{"type":"hologram","x":1}`), &block); err != nil || block.Other != "hologram" {
		t.Errorf("a block of a kind not known reads as %+v, %v", block, err)
	}
	if err := json.Unmarshal([]byte(`{"text":"no kind"}`), &block); err == nil {
		t.Error("a block that says no kind was read")
	}
	if _, err := json.Marshal(ContentBlock{}); err == nil {
		t.Error("a block that holds nothing was written")
	}
	// A request as an editor writes it
	var prompt PromptRequest
	if err := json.Unmarshal([]byte(`{"sessionId":"s1","prompt":[{"type":"text","text":"fix it"},{"type":"resource","resource":{"uri":"file:///a.go",`+
		`"mimeType":"text/x-go","text":"package a"}},{"type":"resource_link","uri":"file:///b.go","name":"b.go"}]}`), &prompt); err != nil ||
		len(prompt.Prompt) != 3 || prompt.Prompt[0].Text.Text != "fix it" || *prompt.Prompt[1].Resource.Resource.Text != "package a" ||
		prompt.Prompt[2].Link.Name != "b.go" {
		t.Errorf("a prompt reads as %+v, %v", prompt, err)
	}
	var asked RequestPermissionResponse
	if err := json.Unmarshal([]byte(`{"outcome":{"outcome":"selected","optionId":"deny"}}`), &asked); err != nil || asked.Outcome.OptionID != "deny" {
		t.Errorf("an answer to a request for permission reads as %+v, %v", asked, err)
	}
}
