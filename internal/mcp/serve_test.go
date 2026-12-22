package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// testServer returns a Server with an echo tool, a failing one and one that waits to be cancelled, whose tool list grows by a fourth
// tool once grow runs, and which tells what follows it when it may have changed.
func testServer() (srv *Server, grow func()) {
	var mu sync.Mutex
	more := false
	var heard []func()
	srv = &Server{Name: "icebath", Version: "1.0.0", Instructions: "Tools for tests."}
	srv.Tools = func(context.Context) ([]ServerTool, error) {
		mu.Lock()
		defer mu.Unlock()
		tools := []ServerTool{
			{Name: "echo", Description: "Says its text back.", InputSchema: map[string]any{"type": "object"},
				Handler: func(_ context.Context, arguments map[string]any) (string, error) {
					return arguments["text"].(string), nil
				}},
			{Name: "broken", Description: "Always fails.", Handler: func(context.Context, map[string]any) (string, error) {
				return "", errors.New("The tool failed.")
			}},
			{Name: "wait", Description: "Waits until it is cancelled.", Handler: func(ctx context.Context, _ map[string]any) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			}},
		}
		if more {
			tools = append(tools, ServerTool{Name: "extra", Description: "Arrived later."})
		}
		return tools, nil
	}
	srv.Follow = func(changed func()) func() {
		mu.Lock()
		heard = append(heard, changed)
		mu.Unlock()
		return func() {}
	}
	return srv, func() {
		mu.Lock()
		more = true
		told := heard
		mu.Unlock()
		for _, changed := range told {
			changed()
		}
	}
}

// request builds a JSON-RPC request.
func request(t *testing.T, id int, method string, params any) *Message {
	t.Helper()
	msg, err := NewRequest(method, params)
	if err != nil {
		t.Fatal(err)
	}
	msg.ID = json.RawMessage(strings.TrimSpace(string(mustJSON(t, id))))
	return msg
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestServerAnswersTheHandshakeToolsAndUnknownMethods verifies that initialize agrees on a revision the client asks for when this server
// speaks it and on its own otherwise, declares tool list notifications when the tools can change, and that ping, tools/list and
// tools/call answer, a failing tool is a result marked as an error, and an unknown tool or method is a protocol error.
func TestServerAnswersTheHandshakeToolsAndUnknownMethods(t *testing.T) {
	srv, _ := testServer()
	for asked, want := range map[string]string{"2025-03-26": "2025-03-26", "1999-01-01": HandshakeVersion} {
		answer := srv.Answer(t.Context(), request(t, 1, MethodInitialize, InitializeParams{ProtocolVersion: asked,
			ClientInfo: Implementation{Name: "client"}}))
		var result InitializeResult
		if answer.Error != nil || json.Unmarshal(answer.Result, &result) != nil {
			t.Fatalf("initialize asking %s = %+v", asked, answer)
		}
		if result.ProtocolVersion != want || result.ServerInfo.Name != "icebath" || result.Instructions != "Tools for tests." ||
			result.Capabilities.Tools["listChanged"] != true || srv.Agreed() != want {
			t.Errorf("initialize asking %s = %+v, agreed %s, want revision %s", asked, result, srv.Agreed(), want)
		}
	}
	if answer := srv.Answer(t.Context(), request(t, 2, MethodPing, nil)); answer.Error != nil || string(answer.Result) != "{}" {
		t.Errorf("ping = %+v", answer)
	}
	listed := srv.Answer(t.Context(), request(t, 3, MethodToolsList, nil))
	var tools struct {
		Tools []Tool `json:"tools"`
	}
	if listed.Error != nil || json.Unmarshal(listed.Result, &tools) != nil || len(tools.Tools) != 3 || tools.Tools[0].Name != "echo" ||
		tools.Tools[1].InputSchema["type"] != "object" {
		t.Errorf("tools/list = %s", listed.Result)
	}
	called := srv.Answer(t.Context(), request(t, 4, MethodToolsCall, map[string]any{"name": "echo", "arguments": map[string]any{"text": "hi"}}))
	var result CallToolResult
	if called.Error != nil || json.Unmarshal(called.Result, &result) != nil || result.IsError || result.Text() != "hi" {
		t.Errorf("tools/call echo = %+v", called)
	}
	failed := srv.Answer(t.Context(), request(t, 5, MethodToolsCall, map[string]any{"name": "broken"}))
	if failed.Error != nil || json.Unmarshal(failed.Result, &result) != nil || !result.IsError || result.Text() != "The tool failed." {
		t.Errorf("tools/call broken = %+v", failed)
	}
	if unknown := srv.Answer(t.Context(), request(t, 6, MethodToolsCall, map[string]any{"name": "nothing"})); unknown.Error == nil ||
		unknown.Error.Code != CodeInvalidParams {
		t.Errorf("tools/call of an unknown tool = %+v, want invalid params", unknown)
	}
	if missing := srv.Answer(t.Context(), request(t, 7, "resources/list", nil)); missing.Error == nil || missing.Error.Code != CodeMethodNotFound {
		t.Errorf("resources/list = %+v, want method not found", missing)
	}
	note, _ := NewNotification(MethodInitialized, nil)
	if answer := srv.Answer(t.Context(), note); answer != nil {
		t.Errorf("a notification was answered with %+v", answer)
	}
}

// TestExchangeAnswersCancelsAndTellsChanges verifies that a session carried over a stream of frames answers a frame that is not
// JSON-RPC with a parse error and a null id, cancels the request a notifications/cancelled names without answering it, tells of a change
// of the tool list once the client listed it, and ends when the stream does.
func TestExchangeAnswersCancelsAndTellsChanges(t *testing.T) {
	srv, grow := testServer()
	frames := make(chan []byte, 8)
	answers := make(chan *Message, 8)
	done := make(chan error, 1)
	go func() {
		done <- srv.Exchange(t.Context(), func() ([]byte, error) {
			frame, ok := <-frames
			if !ok {
				return nil, io.EOF
			}
			return frame, nil
		}, func(msg *Message) error {
			answers <- msg
			return nil
		})
	}()
	next := func() *Message {
		t.Helper()
		select {
		case msg := <-answers:
			return msg
		case <-time.After(5 * time.Second):
			t.Fatal("no answer within 5 seconds")
			return nil
		}
	}
	frames <- []byte("{not json")
	if parsed := next(); parsed.Error == nil || parsed.Error.Code != CodeParseError || string(parsed.ID) != "null" {
		t.Errorf("a frame that is not JSON-RPC was answered with %+v, want a parse error with a null id", parsed)
	}
	frames <- mustJSON(t, request(t, 1, MethodToolsCall, map[string]any{"name": "wait"}))
	cancelled, _ := NewNotification(MethodCancelled, map[string]any{"requestId": 1})
	frames <- mustJSON(t, cancelled)
	frames <- mustJSON(t, request(t, 2, MethodToolsList, nil))
	if listed := next(); string(listed.ID) != "2" || listed.Error != nil {
		t.Errorf("tools/list = %+v, want its answer, and none for the cancelled call", listed)
	}
	grow()
	if told := next(); told.Method != MethodToolsListChanged {
		t.Errorf("after the tools changed the session sent %+v, want %s", told, MethodToolsListChanged)
	}
	close(frames)
	if err := <-done; err != nil {
		t.Errorf("Exchange = %v, want nil at the end of the stream", err)
	}
	select {
	case extra := <-answers:
		t.Errorf("the session sent %+v after the stream ended", extra)
	default:
	}
}

// post sends body to the endpoint at url with the session header when session is set, and returns the status, the session the answer
// names and the decoded answer.
func post(t *testing.T, url, session string, body any) (int, string, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(string(mustJSON(t, body))))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set(SessionHeader, session)
		req.Header.Set(VersionHeader, HandshakeVersion)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get(SessionHeader), data
}

// TestServingCarriesSessionsOverStreamableHTTP verifies the Streamable HTTP transport: initialize starts a session and names it, a
// notification is accepted with 202, requests of the session are answered as JSON and a batch as an array, a request without the session
// header is refused with 400 and one of another owner or an ended session with 404, the event stream tells a change of the tool list and
// replays it from Last-Event-ID, and DELETE ends the session.
func TestServingCarriesSessionsOverStreamableHTTP(t *testing.T) {
	srv, grow := testServer()
	var serving Serving
	owner := "alpha"
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serving.Serve(w, r, owner, func() (*Server, error) { return srv, nil })
	}))
	t.Cleanup(web.Close)
	t.Cleanup(serving.Close)
	status, session, body := post(t, web.URL, "", request(t, 1, MethodInitialize, InitializeParams{ProtocolVersion: HandshakeVersion}))
	if status != http.StatusOK || session == "" || !strings.Contains(string(body), `"protocolVersion":"`+HandshakeVersion+`"`) {
		t.Fatalf("initialize = %d, session %q, %s", status, session, body)
	}
	note, _ := NewNotification(MethodInitialized, nil)
	if status, _, _ := post(t, web.URL, session, note); status != http.StatusAccepted {
		t.Errorf("notifications/initialized = %d, want 202", status)
	}
	status, _, body = post(t, web.URL, session, request(t, 2, MethodToolsList, nil))
	var listed Message
	if status != http.StatusOK || json.Unmarshal(body, &listed) != nil || !strings.Contains(string(listed.Result), `"echo"`) {
		t.Errorf("tools/list = %d, %s", status, body)
	}
	status, _, body = post(t, web.URL, session, []*Message{request(t, 3, MethodPing, nil),
		request(t, 4, MethodToolsCall, map[string]any{"name": "echo", "arguments": map[string]any{"text": "batched"}})})
	var batch []Message
	if status != http.StatusOK || json.Unmarshal(body, &batch) != nil || len(batch) != 2 || !strings.Contains(string(batch[1].Result), "batched") {
		t.Errorf("batch = %d, %s", status, body)
	}
	if status, _, _ := post(t, web.URL, "", request(t, 5, MethodPing, nil)); status != http.StatusBadRequest {
		t.Errorf("a request without Mcp-Session-Id = %d, want 400", status)
	}
	owner = "beta"
	if status, _, _ := post(t, web.URL, session, request(t, 6, MethodPing, nil)); status != http.StatusNotFound {
		t.Errorf("a request of another owner = %d, want 404", status)
	}
	owner = "alpha"

	stream, err := http.NewRequestWithContext(t.Context(), http.MethodGet, web.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	stream.Header.Set("Accept", "text/event-stream")
	stream.Header.Set(SessionHeader, session)
	resp, err := http.DefaultClient.Do(stream)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("GET = %d %s, want an event stream", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	grow()
	lines := bufio.NewReader(resp.Body)
	var id, data string
	for data == "" {
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the event stream: %v", err)
		}
		switch {
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimSpace(strings.TrimPrefix(line, "id: "))
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		}
	}
	resp.Body.Close()
	if id != "1" || !strings.Contains(data, MethodToolsListChanged) {
		t.Errorf("event %s = %s, want event 1 telling %s", id, data, MethodToolsListChanged)
	}
	replay, err := http.NewRequestWithContext(t.Context(), http.MethodGet, web.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	replay.Header.Set("Accept", "text/event-stream")
	replay.Header.Set(SessionHeader, session)
	replay.Header.Set(LastEventHeader, "0")
	again, err := http.DefaultClient.Do(replay)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := bufio.NewReader(again.Body).ReadString('\n')
	again.Body.Close()
	if strings.TrimSpace(first) != "id: 1" {
		t.Errorf("a stream reopened from event 0 began with %q, want event 1 replayed", first)
	}

	end, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, web.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	end.Header.Set(SessionHeader, session)
	ended, err := http.DefaultClient.Do(end)
	if err != nil {
		t.Fatal(err)
	}
	ended.Body.Close()
	if ended.StatusCode != http.StatusNoContent {
		t.Errorf("DELETE = %d, want 204", ended.StatusCode)
	}
	if status, _, body := post(t, web.URL, session, request(t, 7, MethodPing, nil)); status != http.StatusNotFound ||
		!strings.Contains(string(body), "-32001") {
		t.Errorf("a request of the ended session = %d %s, want 404 with code -32001", status, body)
	}
	if n := serving.Count(func(string) bool { return true }); n != 0 {
		t.Errorf("%d sessions open after DELETE, want 0", n)
	}
}

// TestServingRefusesWhatTheTransportDoesNotTake verifies that a POST that is not JSON, one whose Accept leaves JSON out, an initialize in
// a batch or with a session, and an unknown protocol revision are refused with the status the transport names.
func TestServingRefusesWhatTheTransportDoesNotTake(t *testing.T) {
	srv, _ := testServer()
	var serving Serving
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serving.Serve(w, r, "alpha", func() (*Server, error) { return srv, nil })
	}))
	t.Cleanup(web.Close)
	t.Cleanup(serving.Close)
	send := func(contentType, accept, session, version, body string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, web.URL, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", accept)
		if session != "" {
			req.Header.Set(SessionHeader, session)
		}
		if version != "" {
			req.Header.Set(VersionHeader, version)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	initialize := string(mustJSON(t, request(t, 1, MethodInitialize, InitializeParams{ProtocolVersion: HandshakeVersion})))
	_, session, _ := post(t, web.URL, "", request(t, 1, MethodInitialize, InitializeParams{ProtocolVersion: HandshakeVersion}))
	ping := string(mustJSON(t, request(t, 2, MethodPing, nil)))
	for _, c := range []struct {
		what                                  string
		contentType, accept, session, version string
		body                                  string
		want                                  int
	}{
		{"text", "text/plain", "application/json", "", "", initialize, http.StatusUnsupportedMediaType},
		{"no JSON accepted", "application/json", "text/event-stream", "", "", initialize, http.StatusNotAcceptable},
		{"not JSON-RPC", "application/json", "application/json", session, "", "{oops", http.StatusBadRequest},
		{"initialize in a batch", "application/json", "application/json", "", "", "[" + initialize + "]", http.StatusBadRequest},
		{"initialize with a session", "application/json", "application/json", session, "", initialize, http.StatusBadRequest},
		{"unknown revision", "application/json", "application/json", session, "1999-01-01", ping, http.StatusBadRequest},
		{"a known revision", "application/json; charset=utf-8", "*/*", session, HandshakeVersion, ping, http.StatusOK},
	} {
		if got := send(c.contentType, c.accept, c.session, c.version, c.body); got != c.want {
			t.Errorf("%s = %d, want %d", c.what, got, c.want)
		}
	}
}
