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

// end implements Handler for connection tests.
type end struct {
	mu       sync.Mutex
	notified []string
	// Closed when the "wait" request context is canceled.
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
		// Answer by issuing a nested request back to the caller.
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

// joined creates two bidirectional pipe-connected Conns.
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
		t.Fatalf("echo returned %v, %v", got, err)
	}
	// A nil result encodes as an empty JSON object.
	var none map[string]any
	if err := a.Call(ctx, "nothing", nil, &none); err != nil || none == nil || len(none) != 0 {
		t.Errorf("empty result returned %v, %v", none, err)
	}
	err := a.Call(ctx, "refuse", nil, nil)
	if failed, ok := err.(*Error); !ok || failed.Code != CodeInvalidParams || failed.Error() != "Invalid params: no such thing" {
		t.Errorf("refuse returned %v", err)
	}
	err = a.Call(ctx, "break", nil, nil)
	if failed, ok := err.(*Error); !ok || failed.Code != CodeInternalError || failed.Error() != "Internal error: it broke" {
		t.Errorf("break returned %v", err)
	}
	err = a.Call(ctx, "no such method", nil, nil)
	if failed, ok := err.(*Error); !ok || failed.Code != CodeMethodNotFound {
		t.Errorf("missing method returned %v", err)
	}
	// Handlers can issue nested calls back to the peer.
	if err := a.Call(ctx, "ask back", nil, &got); err != nil || got["from"] != "the handler" {
		t.Errorf("nested call returned %v, %v", got, err)
	}
	_ = here

	// Notifications are delivered in FIFO order.
	for i := range 50 {
		if err := a.Notify("step", map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); len(there.told()) < 50; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("received %d notifications, want 50", len(there.told()))
		}
	}
	for i, told := range there.told() {
		var held struct{ N int }
		json.Unmarshal([]byte(strings.TrimPrefix(told, "step ")), &held)
		if held.N != i {
			t.Fatalf("notification %d arrived out of order: %q", i, told)
		}
	}

	// Canceling a call sends $/cancel_request to the peer.
	waiting, giveUp := context.WithCancel(ctx)
	failed := make(chan error, 1)
	go func() { failed <- a.Call(waiting, "wait", nil, nil) }()
	time.Sleep(50 * time.Millisecond)
	giveUp()
	if err := <-failed; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled call returned %v, want context.Canceled", err)
	}
	select {
	case <-there.stopped:
	case <-time.After(5 * time.Second):
		t.Error("peer handler did not observe cancellation")
	}
}

func TestConnectionEnds(t *testing.T) {
	a, _, b, _ := joined(t)
	failed := make(chan error, 1)
	go func() { failed <- a.Call(context.Background(), "wait", nil, nil) }()
	time.Sleep(50 * time.Millisecond)
	// Closing the connection fails pending and subsequent calls with ErrClosed.
	a.Close()
	if err := <-failed; !errors.Is(err, ErrClosed) {
		t.Errorf("pending call returned %v, want ErrClosed", err)
	}
	if err := a.Call(context.Background(), "echo", nil, nil); !errors.Is(err, ErrClosed) {
		t.Errorf("post-close call returned %v, want ErrClosed", err)
	}
	_ = b
}

// TestLinesThatAreNoMessages verifies error responses for malformed JSON, oversized lines, and missing trailing newlines.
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
			t.Fatal("timed out waiting for connection output")
		}
		var got map[string]any
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatalf("invalid JSON response %q", line)
		}
		return got
	}
	go func() {
		io.WriteString(writes, "not valid JSON\n")
		io.WriteString(writes, `{"jsonrpc":"2.0","id":"q1","method":"echo","params":{"padding":"`+strings.Repeat("x", 400)+`"}}`+"\n")
		io.WriteString(writes, "\n")
		io.WriteString(writes, `{"jsonrpc":"2.0","id":"q2","method":"echo","params":{"ok":true}}`+"\r\n")
		// Final message without a trailing newline.
		io.WriteString(writes, `{"jsonrpc":"2.0","id":7,"method":"echo","params":{"last":1}}`)
		writes.Close()
	}()
	if got := next(); got["id"] != nil || got["error"].(map[string]any)["code"] != float64(CodeParseError) {
		t.Errorf("malformed JSON returned %v", got)
	}
	if got := next(); got["id"] != "q1" || got["error"].(map[string]any)["code"] != float64(CodeInvalidRequest) {
		t.Errorf("oversized line returned %v", got)
	}
	// Concurrent handlers may reply in either order.
	answered := map[any]map[string]any{}
	for range 2 {
		got := next()
		answered[got["id"]] = got
	}
	if got := answered["q2"]; got == nil || got["result"].(map[string]any)["ok"] != true || got["jsonrpc"] != "2.0" {
		t.Errorf("string-ID request returned %v", answered)
	}
	if got := answered[float64(7)]; got == nil || got["result"].(map[string]any)["last"] != float64(1) {
		t.Errorf("EOF-terminated line returned %v", answered)
	}
	select {
	case <-conn.Done():
	case <-time.After(5 * time.Second):
		t.Error("Serve did not exit after EOF")
	}
}

// TestShapes verifies JSON round-tripping and unknown-variant preservation for union types.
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
			t.Errorf("marshal(%+v) = %s (%v), want %s", c.value, data, err, c.want)
			continue
		}
		// Verify unmarshal round-trip.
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
			t.Errorf("round-trip(%s) = %s (%v)", c.want, again, err)
		}
	}
	// Unknown union variants are preserved across round-trips.
	var update SessionUpdate
	if err := json.Unmarshal([]byte(`{"sessionUpdate":"something_new","x":1}`), &update); err != nil || update.Other != "something_new" {
		t.Errorf("unknown update unmarshaled as %+v (%v)", update, err)
	}
	if data, _ := json.Marshal(update); string(data) != `{"sessionUpdate":"something_new","x":1}` {
		t.Errorf("unknown update re-marshaled as %s", data)
	}
	var block ContentBlock
	if err := json.Unmarshal([]byte(`{"type":"hologram","x":1}`), &block); err != nil || block.Other != "hologram" {
		t.Errorf("unknown block unmarshaled as %+v (%v)", block, err)
	}
	if err := json.Unmarshal([]byte(`{"text":"no kind"}`), &block); err == nil {
		t.Error("expected error unmarshaling block without type")
	}
	if _, err := json.Marshal(ContentBlock{}); err == nil {
		t.Error("expected error marshaling empty ContentBlock")
	}
	// Unmarshal a client prompt and permission response.
	var prompt PromptRequest
	if err := json.Unmarshal([]byte(`{"sessionId":"s1","prompt":[{"type":"text","text":"fix it"},{"type":"resource","resource":{"uri":"file:///a.go",`+
		`"mimeType":"text/x-go","text":"package a"}},{"type":"resource_link","uri":"file:///b.go","name":"b.go"}]}`), &prompt); err != nil ||
		len(prompt.Prompt) != 3 || prompt.Prompt[0].Text.Text != "fix it" || *prompt.Prompt[1].Resource.Resource.Text != "package a" ||
		prompt.Prompt[2].Link.Name != "b.go" {
		t.Errorf("unmarshal PromptRequest = %+v (%v)", prompt, err)
	}
	var asked RequestPermissionResponse
	if err := json.Unmarshal([]byte(`{"outcome":{"outcome":"selected","optionId":"deny"}}`), &asked); err != nil || asked.Outcome.OptionID != "deny" {
		t.Errorf("unmarshal RequestPermissionResponse = %+v (%v)", asked, err)
	}
}

type idHandler struct {
	started    chan struct{}
	canceled   chan struct{}
	afterBegan chan struct{}
	afterHold  chan struct{}
}

func (h *idHandler) Request(ctx context.Context, method string, _ json.RawMessage) (any, error) {
	switch method {
	case "park":
		select {
		case h.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		select {
		case h.canceled <- struct{}{}:
		default:
		}
		return nil, ctx.Err()
	case "after":
		return Then{
			Result: map[string]any{"ok": true},
			After: func() {
				close(h.afterBegan)
				<-h.afterHold
			},
		}, nil
	case "echo":
		return map[string]any{"ok": true}, nil
	}
	return nil, MethodNotFound(method)
}

func (*idHandler) Notification(context.Context, string, json.RawMessage) {}

// TestRequestIDs verifies request ID normalization, string and numeric cancellation, duplicate in-flight rejection,
// and immediate ID reuse after a response is written while Then.After is still running.
func TestRequestIDs(t *testing.T) {
	if got, want := requestKey(json.RawMessage("1")), requestKey(json.RawMessage("1.0")); got != want {
		t.Fatalf("requestKey(1) = %q, requestKey(1.0) = %q, want equal", got, want)
	}
	if got, want := requestKey(json.RawMessage("100")), requestKey(json.RawMessage("1e2")); got != want {
		t.Fatalf("requestKey(100) = %q, requestKey(1e2) = %q, want equal", got, want)
	}
	if got, want := requestKey(json.RawMessage(`"1"`)), requestKey(json.RawMessage("1")); got == want {
		t.Fatalf("string and numeric request IDs collided at %q", got)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &idHandler{
		started:    make(chan struct{}, 4),
		canceled:   make(chan struct{}, 4),
		afterBegan: make(chan struct{}),
		afterHold:  make(chan struct{}),
	}
	conn := NewConn(inR, outW, h)
	go conn.Serve(t.Context())
	releaseAfter := sync.OnceFunc(func() { close(h.afterHold) })
	t.Cleanup(func() {
		releaseAfter()
		inW.Close()
		outW.Close()
		<-conn.Done()
	})
	answers := bufio.NewReader(outR)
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
		select {
		case got := <-came:
			if got.err != nil {
				t.Fatal(got.err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(got.line, &decoded); err != nil {
				t.Fatalf("invalid JSON response %q: %v", got.line, err)
			}
			return decoded
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for response")
			return nil
		}
	}
	send := func(line string) {
		t.Helper()
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	waitCh := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
		}
	}

	// String request ID canceled by $/cancel_request with matching string requestId.
	send(`{"jsonrpc":"2.0","id":"a","method":"park","params":{}}`)
	waitCh(h.started, "string-id park start")
	send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"a"}}`)
	waitCh(h.canceled, "string-id park cancel")
	if got := next(); got["id"] != "a" || got["error"] == nil {
		t.Fatalf("canceled string-id response = %v, want id \"a\" with error", got)
	}

	// Duplicate in-flight numeric ID (1 vs 1.0) returns CodeInvalidRequest, and 1.0 cancels 1.
	send(`{"jsonrpc":"2.0","id":1,"method":"park","params":{}}`)
	waitCh(h.started, "numeric-id park start")
	send(`{"jsonrpc":"2.0","id":1.0,"method":"echo","params":{}}`)
	dup := next()
	errObj, _ := dup["error"].(map[string]any)
	dataObj, _ := errObj["data"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(CodeInvalidRequest) ||
		dataObj["details"] != "The request id is already in use by a request that has not finished." {
		t.Fatalf("duplicate id response = %v, want CodeInvalidRequest with full detail", dup)
	}
	send(`{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":1.0}}`)
	waitCh(h.canceled, "numeric-id park cancel via 1.0")
	if got := next(); got["id"] != float64(1) || got["error"] == nil {
		t.Fatalf("canceled numeric-id response = %v, want id 1 with error", got)
	}

	// Reusing an ID right after its response is served succeeds even while Then.After is still running.
	send(`{"jsonrpc":"2.0","id":7,"method":"after","params":{}}`)
	if got := next(); got["id"] != float64(7) || got["error"] != nil {
		t.Fatalf("first id 7 response = %v, want success", got)
	}
	waitCh(h.afterBegan, "Then.After running")
	send(`{"jsonrpc":"2.0","id":7,"method":"echo","params":{}}`)
	if got := next(); got["id"] != float64(7) || got["error"] != nil {
		t.Fatalf("reused id 7 response while After ran = %v, want success", got)
	}
	releaseAfter()
}
