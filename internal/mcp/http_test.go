package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// TestHTTPStatusErrorShowsSafeText verifies that HTTPStatusError redacts URL credentials, strips TAG characters, and truncates the single-line body excerpt while leaving Body unmodified.
func TestHTTPStatusErrorShowsSafeText(t *testing.T) {
	body := "<p>" + hostile + "</p>\n" + strings.Repeat("more ", 100)
	failure := &HTTPStatusError{Status: http.StatusBadGateway, Method: http.MethodPost, URL: home + "/mcp?api_key=secretvalue", Body: body}
	got := failure.Error()
	keepsSafe(t, "error message", got)
	shown, opened := strings.CutPrefix(got, "Server returned an error response (HTTP status 502 from POST "+home+"/mcp?[REDACTED]: ")
	shown, closed := strings.CutSuffix(shown, ")")
	if !opened || !closed || !strings.HasPrefix(shown, "<p>refused [REDACTED] more more") || strings.Contains(shown, "\n") ||
		utf8.RuneCountInString(shown) != rejectionChars {
		t.Errorf("unexpected error message: %q", got)
	}
	if failure.Body != body {
		t.Errorf("Error() mutated Body to %q", failure.Body)
	}
	bare := &HTTPStatusError{Status: http.StatusNotFound, Method: http.MethodGet, URL: home + "/sse"}
	if got, want := bare.Error(), "Server returned an error response (HTTP status 404 from GET "+home+"/sse)"; got != want {
		t.Errorf("empty-body error = %q, want %q", got, want)
	}
}

// TestBodyHeadCutsAfterRedacting verifies that BodyHead redacts secrets before truncating so multi-line secrets spanning the boundary are masked completely.
func TestBodyHeadCutsAfterRedacting(t *testing.T) {
	material := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASC", 12)
	body := "refused:\n-----BEGIN PRIVATE KEY-----\n" + material + "\n-----END PRIVATE KEY-----\n" + hostile
	if got, want := BodyHead(body), "refused: [REDACTED PRIVATE KEY] refused [REDACTED]"; got != want {
		t.Errorf("BodyHead() = %q, want %q", got, want)
	}
	if got := BodyHead("  plain\n\ttext  "); got != "plain text" {
		t.Errorf("BodyHead(plain) = %q", got)
	}
}

// TestRejectionKeepsSafeText verifies that transport.Rejection() redacts URLs and single-line bodies before storing them.
func TestRejectionKeepsSafeText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"`+hostile+`"}`+"\n"+strings.Repeat("x ", 400))
	}))
	defer server.Close()
	transport, err := StartStreamableHTTP(HTTPOptions{URL: server.URL + "/mcp?token=secretvalue"})
	if err != nil {
		t.Fatal(err)
	}
	defer returns(t, "the transport to close", transport.Close)
	msg, err := NewRequest(MethodToolsCall, map[string]any{"name": "build"})
	if err != nil {
		t.Fatal(err)
	}
	err = returns(t, "Send of a request answered 400 to return", func() error { return transport.Send(context.Background(), msg) })
	if status, ok := errors.AsType[*HTTPStatusError](err); !ok || status.Status != http.StatusBadRequest {
		t.Fatalf("HTTP 400 response error = %v", err)
	}
	rejection := transport.Rejection()
	for what, text := range map[string]string{"error": err.Error(), "URL": rejection.URL, "body": rejection.Body,
		"description": rejection.Describe()} {
		keepsSafe(t, what, text)
	}
	if rejection.URL != server.URL+"/mcp?[REDACTED]" {
		t.Errorf("rejection.URL = %q", rejection.URL)
	}
	if !strings.HasPrefix(rejection.Body, `{"error":"refused [REDACTED]"} x x`) || utf8.RuneCountInString(rejection.Body) != rejectionChars {
		t.Errorf("rejection.Body = %q", rejection.Body)
	}
	if want := "HTTP status 400 to POST " + rejection.URL + ": " + rejection.Body; rejection.Describe() != want {
		t.Errorf("Describe() = %q, want %q", rejection.Describe(), want)
	}
}

// TestStreamableShowsTheTypeSafely verifies that non-MCP Content-Type errors redact credentials and strip TAG characters.
func TestStreamableShowsTheTypeSafely(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/x-token=secretvalue"+smuggled)
		io.WriteString(w, "<html></html>")
	}))
	defer server.Close()
	transport, err := StartStreamableHTTP(HTTPOptions{URL: server.URL + "/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	defer returns(t, "the transport to close", transport.Close)
	msg, err := NewRequest(MethodToolsCall, map[string]any{"name": "build"})
	if err != nil {
		t.Fatal(err)
	}
	want := "server returned unsupported Content-Type text/x-[REDACTED] (expected MCP response)"
	err = returns(t, "Send of a request answered with an unsupported type to return", func() error {
		return transport.Send(context.Background(), msg)
	})
	if err == nil || err.Error() != want {
		t.Errorf("non-MCP Content-Type error = %v, want %q", err, want)
	}
}

// patience bounds every wait in the tests below, turning a hang into a failure that names what did not happen. Passing runs never
// reach it.
const patience = 10 * time.Second

// within waits for a value from ch and fails the test when none arrives within patience.
func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// returns runs step in the background and returns its result, failing the test when step does not return within patience.
func returns[T any](t *testing.T, what string, step func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- step() }()
	return within(t, what, done)
}

// pinging runs session.Ping on ctx and returns its result, failing the test when Ping does not return within patience whatever ctx does.
func pinging(t *testing.T, ctx context.Context, session *Session) error {
	t.Helper()
	return returns(t, "Ping to return", func() error { return session.Ping(ctx) })
}

// closes closes session when the test ends, failing the test when Close does not return within patience.
func closes(t *testing.T, session *Session) {
	t.Helper()
	t.Cleanup(func() { returns(t, "the session to close", session.Close) })
}

// watched wraps a transport's round tripper to record each request context, count response body reads that find their request
// context already ended, and close reading on the first read of any response body.
type watched struct {
	inner   http.RoundTripper
	reading chan struct{}
	first   sync.Once
	mu      sync.Mutex
	ctxs    []context.Context
	stale   int
}

func (w *watched) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := w.inner.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.ctxs = append(w.ctxs, req.Context())
	w.mu.Unlock()
	resp.Body = &observed{ReadCloser: resp.Body, ctx: req.Context(), watch: w}
	return resp, nil
}

// contexts returns the request contexts of every response so far.
func (w *watched) contexts() []context.Context {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]context.Context(nil), w.ctxs...)
}

// fresh fails the test when a response body was read after its request context had ended.
func (w *watched) fresh(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stale > 0 {
		t.Errorf("%d response body reads found their request context already ended", w.stale)
	}
}

// observed is a response body that reports each read to its watcher.
type observed struct {
	io.ReadCloser
	ctx   context.Context
	watch *watched
}

func (o *observed) Read(p []byte) (int, error) {
	if o.ctx.Err() != nil {
		o.watch.mu.Lock()
		o.watch.stale++
		o.watch.mu.Unlock()
	}
	o.watch.first.Do(func() { close(o.watch.reading) })
	return o.ReadCloser.Read(p)
}

// serve starts a loopback MCP server running handle and returns its address. quit closes when the test ends, before the server shuts
// down, so a handler still waiting on the test returns.
func serve(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, quit <-chan struct{})) string {
	t.Helper()
	quit := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handle(w, r, quit) }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(quit) })
	return server.URL + "/mcp"
}

// dial starts a Streamable HTTP transport to address and watches its round tripper. reading closes on the first body read.
func dial(t *testing.T, address string, reading chan struct{}) (*StreamableHTTP, *watched) {
	t.Helper()
	return start(t, HTTPOptions{URL: address, Server: "srv"}, reading)
}

// start starts a Streamable HTTP transport with opts, watches its round tripper and closes the transport when the test ends. reading
// closes on the first body read.
func start(t *testing.T, opts HTTPOptions, reading chan struct{}) (*StreamableHTTP, *watched) {
	t.Helper()
	transport, err := StartStreamableHTTP(opts)
	if err != nil {
		t.Fatal(err)
	}
	watch := &watched{inner: transport.client.Transport, reading: reading}
	transport.client.Transport = watch
	t.Cleanup(func() { returns(t, "the transport to close", transport.Close) })
	return transport, watch
}

// posted decodes the JSON-RPC message of a POST and reads its body to the end, or returns nil for any other request.
func posted(t *testing.T, r *http.Request) *Message {
	if r.Method != http.MethodPost {
		return nil
	}
	var msg Message
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
		t.Errorf("server read an invalid message: %v", err)
		return nil
	}
	io.Copy(io.Discard, r.Body)
	return &msg
}

// streaming starts an event-stream answer and flushes its headers.
func streaming(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	w.(http.Flusher).Flush()
}

// emit writes one event made of lines and flushes it.
func emit(w http.ResponseWriter, lines string) {
	io.WriteString(w, lines+"\n\n")
	w.(http.Flusher).Flush()
}

// dataOf encodes msg as the data line of an event.
func dataOf(msg *Message) string {
	raw, _ := json.Marshal(msg)
	return "data: " + string(raw)
}

// hold keeps a handler's stream open until the client closes it or the test ends.
func hold(r *http.Request, quit <-chan struct{}) {
	select {
	case <-r.Context().Done():
	case <-quit:
	}
}

// changes returns session options and a channel that OnToolsChanged closes the first time it runs.
func changes() (SessionOptions, chan struct{}) {
	changed := make(chan struct{})
	var once sync.Once
	return SessionOptions{Name: "srv", OnToolsChanged: func() { once.Do(func() { close(changed) }) }}, changed
}

// TestStreamedAnswerArrivesAfterSendReturns verifies that a POST answered as an event stream is read on a live request context after
// Send has returned, so an answer the server writes only then completes the request, and that the context ends once the stream is done.
func TestStreamedAnswerArrivesAfterSendReturns(t *testing.T) {
	reading := make(chan struct{})
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
		select {
		case <-reading:
		case <-quit:
			return
		}
		answer, _ := NewResponse(msg.ID, map[string]any{})
		emit(w, dataOf(answer))
	})
	transport, watch := dial(t, address, reading)
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := pinging(t, ctx, session); err != nil {
		t.Fatalf("Ping answered over an event stream = %v", err)
	}
	watch.fresh(t)
	for _, asked := range watch.contexts() {
		within(t, "the request context to end once its stream is read", asked.Done())
	}
}

// TestLargeJSONAnswerArrivesWhole verifies that a tools/list JSON answer of 256 KiB, written in flushed 4 KiB chunks with the rest held
// back until the client reads, is read whole on a live request context, and that the context ends once the body is closed.
func TestLargeJSONAnswerArrivesWhole(t *testing.T) {
	const count = 256
	listed := make([]map[string]any, count)
	for i := range listed {
		listed[i] = map[string]any{"name": fmt.Sprintf("tool-%03d", i), "description": strings.Repeat("d", 1024),
			"inputSchema": map[string]any{"type": "object"}}
	}
	reading := make(chan struct{})
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		if msg == nil || msg.Method != MethodToolsList {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		answer, _ := NewResponse(msg.ID, map[string]any{"tools": listed})
		raw, _ := json.Marshal(answer)
		if len(raw) < 256<<10 {
			t.Errorf("tools/list answer is %d bytes, want at least 256 KiB", len(raw))
		}
		w.Header().Set("Content-Type", "application/json")
		const chunk = 4 << 10
		for at := 0; at < len(raw); at += chunk {
			w.Write(raw[at:min(at+chunk, len(raw))])
			w.(http.Flusher).Flush()
			if at > 0 {
				continue
			}
			select {
			case <-reading:
			case <-quit:
				return
			}
		}
	})
	transport, watch := dial(t, address, reading)
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	var tools []*Tool
	err := returns(t, "ListTools to return", func() (err error) {
		tools, err = session.ListTools(ctx, nil)
		return err
	})
	if err != nil || len(tools) != count {
		t.Fatalf("ListTools = %d tools, %v; want %d tools", len(tools), err, count)
	}
	for i, tool := range tools {
		if want := fmt.Sprintf("tool-%03d", i); tool.Name != want {
			t.Errorf("tool %d = %q, want %q", i, tool.Name, want)
		}
	}
	watch.fresh(t)
	for _, asked := range watch.contexts() {
		if asked.Err() == nil {
			t.Error("request context still live after the JSON body was read and closed")
		}
	}
}

// TestStandaloneStreamDeliversServerNotifications verifies that the GET stream stays open on a live request context once it is opened,
// so a tools/list_changed notification the server sends only after the client starts reading reaches OnToolsChanged.
func TestStandaloneStreamDeliversServerNotifications(t *testing.T) {
	reading := make(chan struct{})
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
		select {
		case <-reading:
		case <-quit:
			return
		}
		note, _ := NewNotification(MethodToolsListChanged, nil)
		emit(w, dataOf(note))
		hold(r, quit)
	})
	transport, watch := dial(t, address, reading)
	opts, changed := changes()
	session := NewSession(transport, opts)
	closes(t, session)
	session.OpenStream()
	within(t, "OnToolsChanged", changed)
	watch.fresh(t)
	if opened := watch.contexts(); len(opened) != 1 || opened[0].Err() != nil {
		t.Errorf("standalone stream contexts = %d, want 1 still live while the stream is open", len(opened))
	}
}

// TestCloseEndsPendingRequestsAndStreams verifies that an event stream still waiting for its answer stays open on a live request
// context until Close, and that Close then aborts it and a request still waiting for its answer's headers: Close returns, the pending
// Send fails, Receive closes, the stream's request context ends, and the server sees both requests end.
func TestCloseEndsPendingRequestsAndStreams(t *testing.T) {
	streamed, waiting := make(chan struct{}), make(chan struct{})
	ended := make(chan string, 2)
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		switch {
		case msg == nil || !msg.IsRequest():
			w.WriteHeader(http.StatusAccepted)
			return
		case msg.Method == MethodToolsCall:
			streaming(w)
			close(streamed)
		default:
			close(waiting)
		}
		select {
		case <-r.Context().Done():
			ended <- msg.Method
		case <-quit:
		}
	})
	transport, watch := dial(t, address, make(chan struct{}))
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	call, err := NewRequest(MethodToolsCall, map[string]any{"name": "tool-a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := returns(t, "Send of a streamed request to return", func() error { return transport.Send(ctx, call) }); err != nil {
		t.Fatalf("Send of a streamed request = %v", err)
	}
	within(t, "the event stream to open", streamed)
	ping, err := NewRequest(MethodPing, nil)
	if err != nil {
		t.Fatal(err)
	}
	pending := make(chan error, 1)
	go func() { pending <- transport.Send(context.Background(), ping) }()
	within(t, "the pending request to reach the server", waiting)
	asked := watch.contexts()
	if len(asked) != 1 || asked[0].Err() != nil {
		t.Fatalf("the streamed request's context ended before Close: %d response contexts, want 1 still live", len(asked))
	}
	if err := returns(t, "Close to return", transport.Close); err != nil {
		t.Errorf("Close = %v", err)
	}
	if err := within(t, "the pending Send to return", pending); err == nil {
		t.Error("the pending Send succeeded after Close")
	}
	gone := make(chan struct{})
	go func() {
		for range transport.Receive() {
		}
		close(gone)
	}()
	within(t, "Receive to close", gone)
	within(t, "the streamed request's context to end at Close", asked[0].Done())
	seen := map[string]bool{}
	for range 2 {
		seen[within(t, "the server to see a request end", ended)] = true
	}
	if !seen[MethodToolsCall] || !seen[MethodPing] {
		t.Errorf("server saw these requests end: %v, want the streamed request and the pending one", seen)
	}
}

// TestStreamAnsweringANotificationOutlivesItsContext verifies that an event stream the server opens in answer to a notification keeps
// delivering after the context given to Send ends, since that context governs only the notification's delivery.
func TestStreamAnsweringANotificationOutlivesItsContext(t *testing.T) {
	reading, cancelled := make(chan struct{}), make(chan struct{})
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		if msg == nil || !msg.IsNotification() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
		for _, step := range []chan struct{}{reading, cancelled} {
			select {
			case <-step:
			case <-quit:
				return
			}
		}
		note, _ := NewNotification(MethodToolsListChanged, nil)
		emit(w, dataOf(note))
		hold(r, quit)
	})
	transport, watch := dial(t, address, reading)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	note, err := NewNotification(MethodInitialized, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := returns(t, "Send of a notification to return", func() error { return transport.Send(ctx, note) }); err != nil {
		t.Fatalf("Send of a notification = %v", err)
	}
	cancel()
	close(cancelled)
	if got := within(t, "the streamed notification", transport.Receive()); got == nil || got.Method != MethodToolsListChanged {
		t.Errorf("received %+v, want the streamed %s notification", got, MethodToolsListChanged)
	}
	watch.fresh(t)
}

// TestNotificationSendHonorsItsContextWhileReadingTheAnswer verifies that Send of a notification stops reading an accepted answer with a
// body the server holds open once the context given to Send ends, since only an event stream outlives that context.
func TestNotificationSendHonorsItsContextWhileReadingTheAnswer(t *testing.T) {
	reading := make(chan struct{})
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		posted(t, r)
		w.WriteHeader(http.StatusAccepted)
		w.(http.Flusher).Flush()
		hold(r, quit)
	})
	transport, _ := dial(t, address, reading)
	note, err := NewNotification(MethodInitialized, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- transport.Send(ctx, note) }()
	within(t, "Send to start reading the accepted answer", reading)
	cancel()
	within(t, "Send to return once its context ended", result)
}

// TestStreamsAnsweringNotificationsAreBounded verifies that at most detachedMost streams the server opens in answer to notifications
// stay open, and that one past that bound is closed at once.
func TestStreamsAnsweringNotificationsAreBounded(t *testing.T) {
	opened, ended := make(chan struct{}, detachedMost+1), make(chan struct{}, detachedMost+1)
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		if msg == nil || !msg.IsNotification() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
		opened <- struct{}{}
		select {
		case <-r.Context().Done():
			ended <- struct{}{}
		case <-quit:
		}
	})
	transport, _ := dial(t, address, make(chan struct{}))
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	for i := range detachedMost + 1 {
		note, err := NewNotification(MethodProgress, map[string]any{"progressToken": "token-a", "progress": i})
		if err != nil {
			t.Fatal(err)
		}
		err = returns(t, "Send of a notification answered with a stream to return", func() error { return transport.Send(ctx, note) })
		if err != nil {
			t.Fatalf("Send of notification %d = %v", i, err)
		}
	}
	for range detachedMost + 1 {
		within(t, "the server to open a stream in answer to a notification", opened)
	}
	within(t, "the stream past the bound to be closed", ended)
	select {
	case <-ended:
		t.Errorf("a second stream was closed, want the %d within the bound still open", detachedMost)
	default:
	}
}

// TestStreamResumesAfterTheLastEventID verifies that a POST event stream the server ends before answering is resumed, after the server's
// retry hint, with a GET carrying the last event ID, and that the answer on the resumed stream completes the request.
func TestStreamResumesAfterTheLastEventID(t *testing.T) {
	asked := make(chan json.RawMessage, 1)
	resumed := make(chan string, 1)
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method == http.MethodGet {
			select {
			case resumed <- r.Header.Get("Last-Event-ID"):
			default:
			}
			var id json.RawMessage
			select {
			case id = <-asked:
			case <-quit:
				return
			}
			streaming(w)
			answer, _ := NewResponse(id, map[string]any{})
			emit(w, "id: event-2\n"+dataOf(answer))
			return
		}
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case asked <- msg.ID:
		case <-quit:
			return
		}
		streaming(w)
		emit(w, "id: event-1\nretry: 0")
	})
	transport, watch := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := pinging(t, ctx, session); err != nil {
		t.Fatalf("Ping answered on a resumed stream = %v", err)
	}
	if after := within(t, "the resuming GET", resumed); after != "event-1" {
		t.Errorf("resuming GET carried Last-Event-ID %q, want event-1", after)
	}
	watch.fresh(t)
}

// replaying serves a POST request with an event stream that write fills and ends, and answers each resuming GET by replaying the events
// after its Last-Event-ID: the answer, in the event with ID answer, unless the GET resumes after that event. Each Last-Event-ID is sent
// on resumed.
func replaying(t *testing.T, resumed chan<- string, write func(w http.ResponseWriter, answer *Message)) string {
	asked := make(chan json.RawMessage, 1)
	return serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method == http.MethodGet {
			after := r.Header.Get("Last-Event-ID")
			select {
			case resumed <- after:
			default:
			}
			var id json.RawMessage
			select {
			case id = <-asked:
			case <-quit:
				return
			}
			streaming(w)
			if after != "answer" {
				answer, _ := NewResponse(id, map[string]any{})
				emit(w, "id: answer\n"+dataOf(answer))
			}
			hold(r, quit)
			return
		}
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case asked <- msg.ID:
		case <-quit:
			return
		}
		answer, _ := NewResponse(msg.ID, map[string]any{})
		streaming(w)
		write(w, answer)
	})
}

// TestStreamResumesBeforeAnEventCutShort verifies that when a POST stream is cut inside an event, the resuming GET carries the ID of the
// last event that arrived whole, so the server replays the cut event and the request completes.
func TestStreamResumesBeforeAnEventCutShort(t *testing.T) {
	resumed := make(chan string, 1)
	address := replaying(t, resumed, func(w http.ResponseWriter, answer *Message) {
		emit(w, "id: event-1\nretry: 0")
		whole := dataOf(answer)
		io.WriteString(w, "id: answer\n"+whole[:len(whole)/2])
		w.(http.Flusher).Flush()
	})
	transport, _ := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := pinging(t, ctx, session); err != nil {
		t.Errorf("Ping answered by replaying the event cut short = %v", err)
	}
	if after := within(t, "the resuming GET", resumed); after != "event-1" {
		t.Errorf("resuming GET carried Last-Event-ID %q, want event-1, the last event that arrived whole", after)
	}
}

// TestStreamDeliversACutEventWhoseDataArrivedWhole verifies that an event the stream ended before its blank line is delivered when its
// data still decodes, and counts as received, so the resuming GET carries its ID and the server does not replay it.
func TestStreamDeliversACutEventWhoseDataArrivedWhole(t *testing.T) {
	resumed := make(chan string, 1)
	address := replaying(t, resumed, func(w http.ResponseWriter, _ *Message) {
		emit(w, "id: event-1\nretry: 0")
		note, _ := NewNotification(MethodToolsListChanged, nil)
		io.WriteString(w, "id: event-2\n"+dataOf(note)+"\n")
		w.(http.Flusher).Flush()
	})
	transport, _ := dial(t, address, make(chan struct{}))
	opts, changed := changes()
	session := NewSession(transport, opts)
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := pinging(t, ctx, session); err != nil {
		t.Errorf("Ping answered on the resumed stream = %v", err)
	}
	within(t, "OnToolsChanged for the cut event", changed)
	if after := within(t, "the resuming GET", resumed); after != "event-2" {
		t.Errorf("resuming GET carried Last-Event-ID %q, want event-2, the cut event that was delivered", after)
	}
}

// TestStreamEndedUnansweredFailsTheRequest verifies that a POST event stream the server ends with no answer and no event ID to resume
// after fails its request at once with a connection error instead of leaving it waiting for its context.
func TestStreamEndedUnansweredFailsTheRequest(t *testing.T) {
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
	})
	transport, _ := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	err := pinging(t, ctx, session)
	want := "MCP error -32000: Connection closed before the server answered."
	if RPCCode(err) != CodeConnectionClosed || err.Error() != want || !SessionExpired(err) {
		t.Errorf("Ping on a stream that ended unanswered = %v, want %q", err, want)
	}
	if _, accepted := errors.AsType[*UnansweredError](err); !accepted {
		t.Errorf("Ping on a stream that ended unanswered = %T, want an UnansweredError", err)
	}
}

// TestUnansweredRequestIsCancelledOnTheServer verifies that a request is cancelled on the server when its stream ended before the server
// answered, since the protocol asks a client that gives up on a request to say so, while an initialize request is never cancelled.
func TestUnansweredRequestIsCancelledOnTheServer(t *testing.T) {
	pinged, cancelled := make(chan json.RawMessage, 1), make(chan json.RawMessage, 2)
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		switch {
		case msg == nil:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case msg.Method == MethodCancelled:
			var params struct {
				ID json.RawMessage `json:"requestId"`
			}
			json.Unmarshal(msg.Params, &params)
			select {
			case cancelled <- params.ID:
			default:
			}
			w.WriteHeader(http.StatusAccepted)
		case msg.IsRequest():
			if msg.Method == MethodPing {
				select {
				case pinged <- msg.ID:
				default:
				}
			}
			streaming(w)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	})
	transport, _ := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	initialized := returns(t, "Initialize to return", func() error {
		_, err := session.Initialize(ctx)
		return err
	})
	if RPCCode(initialized) != CodeConnectionClosed {
		t.Fatalf("Initialize on a stream that ended unanswered = %v, want a connection error", initialized)
	}
	select {
	case id := <-cancelled:
		t.Errorf("the client cancelled request %s after Initialize failed, want initialize never cancelled", id)
	default:
	}
	if err := pinging(t, ctx, session); RPCCode(err) != CodeConnectionClosed {
		t.Fatalf("Ping on a stream that ended unanswered = %v, want a connection error", err)
	}
	id, want := within(t, "the cancellation of the unanswered ping", cancelled), within(t, "the ping to reach the server", pinged)
	if IDKey(id) != IDKey(want) {
		t.Errorf("the client cancelled request %s, want the unanswered ping %s", id, want)
	}
}

// TestOversizedStreamedAnswerFailsWithoutResuming verifies that an event too large to read fails its request at once with the size
// error, which is not taken for an expired session, without resuming a stream that would replay the same event and fail the same way.
func TestOversizedStreamedAnswerFailsWithoutResuming(t *testing.T) {
	var gets atomic.Int32
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
		emit(w, "id: event-1\nretry: 0")
		emit(w, "data: "+strings.Repeat("x", MaxBodyBytes+1))
	})
	transport, _ := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	err := pinging(t, ctx, session)
	if !errors.Is(err, ErrBodyTooLarge) || SessionExpired(err) {
		t.Errorf("Ping answered with an oversized event = %v, want the size error and not an expired session", err)
	}
	if n := gets.Load(); n != 0 {
		t.Errorf("the client sent %d resuming GETs, want none", n)
	}
}

// refusing is an Authenticator that adds nothing to requests and fails every authorization challenge as needing sign-in.
type refusing struct{}

func (refusing) Prepare(context.Context, *http.Request) error { return nil }

func (refusing) HandleUnauthorized(context.Context, *http.Request, *http.Response) (bool, error) {
	return false, &NonInteractiveError{Msg: "Sign-in is needed."}
}

// TestResumeStopsOnAnAuthorizationFailure verifies that a resume refused authorization is not tried again and fails its request with the
// authorization error, marked as coming after the server accepted the request.
func TestResumeStopsOnAnAuthorizationFailure(t *testing.T) {
	var gets atomic.Int32
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method == http.MethodGet {
			gets.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
		emit(w, "id: event-1\nretry: 0")
	})
	transport, _ := start(t, HTTPOptions{URL: address, Server: "srv", Auth: refusing{}}, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	err := pinging(t, ctx, session)
	if _, accepted := errors.AsType[*UnansweredError](err); !AuthFailure(err) || !accepted {
		t.Errorf("Ping whose resume was refused authorization = %v, want the authorization failure as an UnansweredError", err)
	}
	if n := gets.Load(); n != 1 {
		t.Errorf("the client sent %d resuming GETs, want 1", n)
	}
}

// TestResumeReportsANonStreamAnswer verifies that a resume answered 200 with something other than an event stream fails the request
// saying so, not as an error status.
func TestResumeReportsANonStreamAnswer(t *testing.T) {
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, "{}")
			return
		}
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		streaming(w)
		emit(w, "id: event-1\nretry: 0")
	})
	transport, _ := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	err := pinging(t, ctx, session)
	if err == nil || !strings.Contains(err.Error(), "with Content-Type application/json instead of an event stream") ||
		strings.Contains(err.Error(), "HTTP status 200") {
		t.Errorf("Ping whose resume was answered with JSON = %v, want it to say the answer was not an event stream", err)
	}
}

// TestStandaloneStreamReopensAfterTheLastEventID verifies that a GET stream the server ends is reopened, after the server's retry hint,
// with a GET carrying the last event ID, and that notifications on the reopened stream still arrive.
func TestStandaloneStreamReopensAfterTheLastEventID(t *testing.T) {
	opened := make(chan string, 2)
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		after := r.Header.Get("Last-Event-ID")
		select {
		case opened <- after:
		default:
		}
		streaming(w)
		if after == "" {
			emit(w, "id: event-1\nretry: 0")
			return
		}
		note, _ := NewNotification(MethodToolsListChanged, nil)
		emit(w, "id: event-2\n"+dataOf(note))
		hold(r, quit)
	})
	transport, watch := dial(t, address, make(chan struct{}))
	opts, changed := changes()
	session := NewSession(transport, opts)
	closes(t, session)
	session.OpenStream()
	within(t, "OnToolsChanged on the reopened stream", changed)
	if first, second := within(t, "the first GET", opened), within(t, "the reopening GET", opened); first != "" || second != "event-1" {
		t.Errorf("GET streams carried Last-Event-ID %q then %q, want none then event-1", first, second)
	}
	watch.fresh(t)
}

// TestStandaloneStreamReopensPastAnOversizedEvent verifies that the GET stream drops an event too large to read and reopens past it, so
// the server does not replay it and later notifications still arrive: after the event's ID when that arrived before the limit, and as a
// fresh stream otherwise.
func TestStandaloneStreamReopensPastAnOversizedEvent(t *testing.T) {
	huge := "data: " + strings.Repeat("x", MaxBodyBytes+1)
	for _, c := range []struct{ name, oversized, want string }{
		{"with its ID", "id: event-2\n" + huge, "event-2"},
		{"without an ID", huge, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			opened := make(chan string, 2)
			var gets atomic.Int32
			address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				if r.Method != http.MethodGet {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				select {
				case opened <- r.Header.Get("Last-Event-ID"):
				default:
				}
				streaming(w)
				if gets.Add(1) == 1 {
					emit(w, "id: event-1\nretry: 0")
					emit(w, c.oversized)
					return
				}
				note, _ := NewNotification(MethodToolsListChanged, nil)
				emit(w, "id: event-3\n"+dataOf(note))
				hold(r, quit)
			})
			transport, _ := dial(t, address, make(chan struct{}))
			opts, changed := changes()
			session := NewSession(transport, opts)
			closes(t, session)
			session.OpenStream()
			within(t, "OnToolsChanged on the stream reopened past the oversized event", changed)
			if first, second := within(t, "the first GET", opened), within(t, "the reopening GET", opened); first != "" || second != c.want {
				t.Errorf("GET streams carried Last-Event-ID %q then %q, want none then %q", first, second, c.want)
			}
		})
	}
}

// TestStandaloneStreamOpensAfterAServerError verifies that a standalone GET stream refused with a server error at the first open is
// tried again, and that notifications on the stream opened then arrive.
func TestStandaloneStreamOpensAfterAServerError(t *testing.T) {
	var gets atomic.Int32
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if gets.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		streaming(w)
		note, _ := NewNotification(MethodToolsListChanged, nil)
		emit(w, dataOf(note))
		hold(r, quit)
	})
	transport, _ := dial(t, address, make(chan struct{}))
	opts, changed := changes()
	session := NewSession(transport, opts)
	closes(t, session)
	session.OpenStream()
	within(t, "OnToolsChanged on the stream opened after a server error", changed)
	if n := gets.Load(); n != 2 {
		t.Errorf("the client sent %d GETs, want the refused one and the one that opened", n)
	}
}

// TestStandaloneStreamReopensAfterAConflict verifies that a reopen answered 409, as a server does while it has not yet seen the old
// stream close, is tried again, and that notifications on the stream reopened then arrive.
func TestStandaloneStreamReopensAfterAConflict(t *testing.T) {
	var gets atomic.Int32
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch gets.Add(1) {
		case 1:
			streaming(w)
			emit(w, "id: event-1\nretry: 0")
			return
		case 2:
			w.WriteHeader(http.StatusConflict)
			return
		}
		streaming(w)
		note, _ := NewNotification(MethodToolsListChanged, nil)
		emit(w, "id: event-2\n"+dataOf(note))
		hold(r, quit)
	})
	transport, _ := dial(t, address, make(chan struct{}))
	opts, changed := changes()
	session := NewSession(transport, opts)
	closes(t, session)
	session.OpenStream()
	within(t, "OnToolsChanged on the stream reopened after a conflict", changed)
	if n := gets.Load(); n != 3 {
		t.Errorf("the client sent %d GETs, want the first, the one refused with 409, and the one that reopened", n)
	}
}

// TestNotificationSendHonorsItsContextWhileReadingAStreamTypedAccept verifies that an accepted answer typed as an event stream is read
// under the context given to Send, like any other accepted answer, since only a successful event stream outlives that context.
func TestNotificationSendHonorsItsContextWhileReadingAStreamTypedAccept(t *testing.T) {
	reading := make(chan struct{})
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		posted(t, r)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusAccepted)
		w.(http.Flusher).Flush()
		hold(r, quit)
	})
	transport, _ := dial(t, address, reading)
	note, err := NewNotification(MethodInitialized, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- transport.Send(ctx, note) }()
	within(t, "Send to start reading the accepted answer", reading)
	cancel()
	within(t, "Send to return once its context ended", result)
}

// TestStandaloneStreamKeepsReopeningThroughAnOutage verifies that the GET stream keeps reopening past resumeTries failed tries, waiting
// longer each time, so notifications arrive again once the server is back.
func TestStandaloneStreamKeepsReopeningThroughAnOutage(t *testing.T) {
	var gets atomic.Int32
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch n := gets.Add(1); {
		case n == 1:
			streaming(w)
			emit(w, "id: event-1\nretry: 0")
			return
		case n < 8:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		streaming(w)
		note, _ := NewNotification(MethodToolsListChanged, nil)
		emit(w, "id: event-2\n"+dataOf(note))
		hold(r, quit)
	})
	transport, _ := dial(t, address, make(chan struct{}))
	opts, changed := changes()
	session := NewSession(transport, opts)
	closes(t, session)
	session.OpenStream()
	within(t, "OnToolsChanged on the stream reopened after the outage", changed)
	if n := gets.Load(); n != 8 {
		t.Errorf("the client sent %d GETs, want the first, the six refused with 503, and the one that reopened", n)
	}
}

// initialized answers an initialize request with a session ID, which later requests send back, and a notification with 202. It reports
// whether it answered r.
func initialized(t *testing.T, w http.ResponseWriter, r *http.Request, msg *Message) bool {
	switch {
	case msg == nil:
		return false
	case msg.Method == MethodInitialize:
		answer, err := NewResponse(msg.ID, map[string]any{"protocolVersion": HandshakeVersion, "capabilities": map[string]any{},
			"serverInfo": map[string]any{"name": "server-a", "version": "1"}})
		if err != nil {
			t.Error(err)
		}
		raw, _ := json.Marshal(answer)
		w.Header().Set("Mcp-Session-Id", "session-a")
		w.Header().Set("Content-Type", "application/json")
		w.Write(raw)
		return true
	case msg.IsNotification():
		w.WriteHeader(http.StatusAccepted)
		return true
	}
	return false
}

// TestStandaloneStreamExpiryEndsTheSession verifies that a GET stream reopened after the server ended the session stops the transport,
// so the session ends and says why, without a DELETE for a session the server no longer has.
func TestStandaloneStreamExpiryEndsTheSession(t *testing.T) {
	var gets, deletes atomic.Int32
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		switch r.Method {
		case http.MethodGet:
			if gets.Add(1) == 1 {
				streaming(w)
				emit(w, "id: event-1\nretry: 0")
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		case http.MethodDelete:
			deletes.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !initialized(t, w, r, posted(t, r)) {
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	transport, _ := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := returns(t, "Initialize to return", func() error {
		_, err := session.Initialize(ctx)
		return err
	}); err != nil {
		t.Fatalf("Initialize = %v", err)
	}
	session.OpenStream()
	within(t, "the session to end once the server ended its session", session.Done())
	if err := session.Err(); err == nil || !strings.Contains(err.Error(), "MCP session expired on server") {
		t.Errorf("session ended with %v, want it to say the server session expired", err)
	}
	if n := deletes.Load(); n != 0 {
		t.Errorf("the client sent %d DELETE requests for a session the server already ended, want none", n)
	}
}

// TestStandaloneStreamInitialRetryExpiryEndsTheSession verifies that when the initial GET fails transiently and the
// subsequent resume attempt receives 404 for an active session, listen expires the transport without sending DELETE.
func TestStandaloneStreamInitialRetryExpiryEndsTheSession(t *testing.T) {
	var gets, deletes atomic.Int32
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		switch r.Method {
		case http.MethodGet:
			if gets.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		case http.MethodDelete:
			deletes.Add(1)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !initialized(t, w, r, posted(t, r)) {
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	transport, _ := dial(t, address, make(chan struct{}))
	session := NewSession(transport, SessionOptions{Name: "srv"})
	closes(t, session)
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := returns(t, "Initialize to return", func() error {
		_, err := session.Initialize(ctx)
		return err
	}); err != nil {
		t.Fatalf("Initialize = %v", err)
	}
	session.OpenStream()
	within(t, "the session to end after initial GET retry returns 404", session.Done())
	if err := session.Err(); err == nil || !strings.Contains(err.Error(), "MCP session expired on server") {
		t.Errorf("session ended with %v, want ErrSessionExpired", err)
	}
	if n := gets.Load(); n < 2 {
		t.Errorf("GET count = %d, want at least 2", n)
	}
	if n := deletes.Load(); n != 0 {
		t.Errorf("DELETE count = %d, want 0", n)
	}
}

// TestRequestCancelledAfterItReachedTheServerIsCancelledThere verifies that a request is reported as one the server may have acted on,
// and is cancelled on the server, when its context ends after the server received it: while the POST still waits for its answer's
// headers, and after the server accepted it without an answer.
func TestRequestCancelledAfterItReachedTheServerIsCancelledThere(t *testing.T) {
	for _, accepting := range []bool{false, true} {
		asked, cancelled := make(chan json.RawMessage, 1), make(chan json.RawMessage, 1)
		address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
			msg := posted(t, r)
			switch {
			case msg == nil:
				w.WriteHeader(http.StatusMethodNotAllowed)
			case msg.Method == MethodCancelled:
				var params struct {
					ID json.RawMessage `json:"requestId"`
				}
				json.Unmarshal(msg.Params, &params)
				select {
				case cancelled <- params.ID:
				default:
				}
				w.WriteHeader(http.StatusAccepted)
			case msg.IsRequest():
				select {
				case asked <- msg.ID:
				default:
				}
				if accepting {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				hold(r, quit)
			default:
				w.WriteHeader(http.StatusAccepted)
			}
		})
		transport, _ := dial(t, address, make(chan struct{}))
		session := NewSession(transport, SessionOptions{Name: "srv"})
		closes(t, session)
		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- session.Ping(ctx) }()
		id := within(t, "the ping to reach the server", asked)
		cancel()
		err := within(t, "Ping to return once its context ended", result)
		if _, reached := errors.AsType[*UnansweredError](err); !errors.Is(err, context.Canceled) || !reached {
			t.Errorf("accepted %v: Ping cancelled after it reached the server = %v, want the cancellation as an UnansweredError", accepting, err)
		}
		if got := within(t, "the cancellation of the ping", cancelled); IDKey(got) != IDKey(id) {
			t.Errorf("accepted %v: the client cancelled request %s, want the ping %s", accepting, got, id)
		}
	}
}

// TestOversizedJSONAnswerIsUnanswered verifies that a JSON answer larger than icebath reads, to a request the server accepted with a
// success status, fails with the size error as one the server may have acted on.
func TestOversizedJSONAnswerIsUnanswered(t *testing.T) {
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		chunk := strings.Repeat("x", 64<<10)
		for written := 0; written <= MaxBodyBytes; written += len(chunk) {
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
		}
	})
	transport, _ := dial(t, address, make(chan struct{}))
	ping, err := NewRequest(MethodPing, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	err = returns(t, "Send of a request answered with oversized JSON to return", func() error { return transport.Send(ctx, ping) })
	if _, reached := errors.AsType[*UnansweredError](err); !errors.Is(err, ErrBodyTooLarge) || !reached {
		t.Errorf("Send answered with oversized JSON = %v, want the size error as an UnansweredError", err)
	}
}

// unprepared is an Authenticator that cannot attach credentials without a sign-in.
type unprepared struct{}

func (unprepared) Prepare(context.Context, *http.Request) error {
	return &NonInteractiveError{Msg: "Sign-in is needed."}
}

func (unprepared) HandleUnauthorized(context.Context, *http.Request, *http.Response) (bool, error) {
	return false, nil
}

// TestFailedRequestsSayWhetherTheServerMayHaveActed verifies, for each way a request can fail, whether the error says the server
// certainly did not act on it (UnsentError) or may have (UnansweredError).
func TestFailedRequestsSayWhetherTheServerMayHaveActed(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	closed := gone.URL + "/mcp"
	gone.Close()
	huge := strconv.Itoa(MaxBodyBytes + 1)
	for _, c := range []struct {
		name string
		// server address, or empty to serve handle
		address string
		auth    Authenticator
		// starts the session with initialize, so requests carry a session ID
		initialize bool
		handle     func(w http.ResponseWriter, r *http.Request, quit <-chan struct{})
		unsent     bool
		// further check on the error, or nil
		also func(err error) bool
	}{
		{name: "connection refused", address: closed, unsent: true},
		{name: "credentials not prepared", auth: unprepared{}, unsent: true, also: AuthFailure,
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) { w.WriteHeader(http.StatusAccepted) }},
		{name: "authorization refused", auth: refusing{}, unsent: true, also: AuthFailure,
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				w.WriteHeader(http.StatusUnauthorized)
			}},
		{name: "client error", unsent: true,
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				w.WriteHeader(http.StatusBadRequest)
			}},
		{name: "ended session", initialize: true, unsent: true, also: func(err error) bool { return errors.Is(err, ErrSessionExpired) },
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) { w.WriteHeader(http.StatusNotFound) }},
		{name: "redirected without end", unsent: true,
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				posted(t, r)
				http.Redirect(w, r, r.URL.Path, http.StatusTemporaryRedirect)
			}},
		{name: "refused with an answer too large to read", unsent: true, also: func(err error) bool { return errors.Is(err, ErrBodyTooLarge) },
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				posted(t, r)
				w.Header().Set("Content-Length", huge)
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				w.(http.Flusher).Flush()
				hold(r, quit)
			}},
		{name: "server error",
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				w.WriteHeader(http.StatusInternalServerError)
			}},
		{name: "connection dropped after the request",
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				posted(t, r)
				panic(http.ErrAbortHandler)
			}},
		{name: "answer cut short",
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				posted(t, r)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", "1000")
				io.WriteString(w, `{"jsonrpc":"2.0"`)
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}},
		{name: "answer unreadable",
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				posted(t, r)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"jsonrpc":`)
			}},
		{name: "accepted with an answer too large to read", also: func(err error) bool { return errors.Is(err, ErrBodyTooLarge) },
			handle: func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
				posted(t, r)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", huge)
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				hold(r, quit)
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			address := c.address
			if address == "" {
				address = serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
					if c.initialize && initialized(t, w, r, posted(t, r)) {
						return
					}
					c.handle(w, r, quit)
				})
			}
			transport, _ := start(t, HTTPOptions{URL: address, Server: "srv", Auth: c.auth}, make(chan struct{}))
			ctx, cancel := context.WithTimeout(context.Background(), patience)
			defer cancel()
			if c.initialize {
				begin, err := NewRequest(MethodInitialize, map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				if err := returns(t, "Send of initialize to return", func() error { return transport.Send(ctx, begin) }); err != nil {
					t.Fatalf("Send of initialize = %v", err)
				}
			}
			ping, err := NewRequest(MethodPing, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = returns(t, "Send of the request to return", func() error { return transport.Send(ctx, ping) })
			_, unsent := errors.AsType[*UnsentError](err)
			_, reached := errors.AsType[*UnansweredError](err)
			if unsent != c.unsent || reached == c.unsent || c.also != nil && !c.also(err) {
				t.Errorf("Send = %v (%T), want an UnsentError %v and an UnansweredError %v", err, err, c.unsent, !c.unsent)
			}
		})
	}
}

// TestStreamDoesNotRepeatACutEventWithoutItsID verifies that an event the stream ended inside its id line, after data that decodes, is
// left to the resumed stream, which replays it whole, so it arrives once.
func TestStreamDoesNotRepeatACutEventWithoutItsID(t *testing.T) {
	asked := make(chan json.RawMessage, 1)
	note, err := NewNotification(MethodToolsListChanged, nil)
	if err != nil {
		t.Fatal(err)
	}
	address := serve(t, func(w http.ResponseWriter, r *http.Request, quit <-chan struct{}) {
		if r.Method == http.MethodGet {
			if r.Header.Get("Last-Event-ID") != "event-1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var id json.RawMessage
			select {
			case id = <-asked:
			case <-quit:
				return
			}
			streaming(w)
			emit(w, "id: event-2\n"+dataOf(note))
			answer, _ := NewResponse(id, map[string]any{})
			emit(w, "id: event-3\n"+dataOf(answer))
			hold(r, quit)
			return
		}
		msg := posted(t, r)
		if msg == nil || !msg.IsRequest() {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case asked <- msg.ID:
		case <-quit:
			return
		}
		streaming(w)
		emit(w, "id: event-1\nretry: 0")
		io.WriteString(w, dataOf(note)+"\nid: event-2")
		w.(http.Flusher).Flush()
	})
	transport, _ := dial(t, address, make(chan struct{}))
	ping, err := NewRequest(MethodPing, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if err := returns(t, "Send of a ping to return", func() error { return transport.Send(ctx, ping) }); err != nil {
		t.Fatalf("Send of a ping = %v", err)
	}
	notes := 0
	for {
		msg := within(t, "the answer to the ping", transport.Receive())
		switch {
		case msg == nil:
			t.Fatal("Receive closed before the answer to the ping")
		case msg.Method == MethodToolsListChanged:
			notes++
			continue
		case !msg.IsResponse() || IDKey(msg.ID) != IDKey(ping.ID):
			continue
		case msg.Error != nil:
			t.Fatalf("the ping failed: %v", msg.Error)
		}
		break
	}
	if notes != 1 {
		t.Errorf("the notification cut inside its id line arrived %d times, want once", notes)
	}
}
