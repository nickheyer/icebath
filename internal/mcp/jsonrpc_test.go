package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// hostile is server text with a credential and an instruction hidden in Unicode TAG characters, the two things that Redact keeps from a
// person and a model
var hostile = "refused token=secretvalue" + smuggled

// keepsSafe fails the test when the text shows the credential in hostile or a Unicode TAG character
func keepsSafe(t *testing.T, what, text string) {
	t.Helper()
	if strings.Contains(text, "secretvalue") || hasTags(text) {
		t.Errorf("%s shows the credential or a TAG character: %q", what, text)
	}
}

// answerer is a transport that answers every request with the result that answer gives for its method
type answerer struct {
	answer func(method string) json.RawMessage
	recv   chan *Message
	once   sync.Once
}

// answering returns a session over an answerer, closed when the test ends
func answering(t *testing.T, answer func(method string) json.RawMessage) *Session {
	t.Helper()
	s := NewSession(&answerer{answer: answer, recv: make(chan *Message, 8)}, SessionOptions{Name: "srv"})
	t.Cleanup(func() { s.Close() })
	return s
}

func (a *answerer) Send(_ context.Context, msg *Message) error {
	if msg.IsRequest() {
		a.recv <- &Message{JSONRPC: "2.0", ID: msg.ID, Result: a.answer(msg.Method)}
	}
	return nil
}

func (a *answerer) Receive() <-chan *Message { return a.recv }

func (a *answerer) Err() error { return nil }

func (a *answerer) Close() error {
	a.once.Do(func() { close(a.recv) })
	return nil
}

func (a *answerer) Label() string { return "test" }

// TestRPCErrorKeepsServerTextSafe checks the text an MCP error gives: the message loses the credential and the TAG characters, the data
// shows as an excerpt, Message and Data keep the exact server text, and the checks that read the server's words still find them.
func TestRPCErrorKeepsServerTextSafe(t *testing.T) {
	data, err := json.MarshalIndent(map[string]string{"detail": "Bearer abc.def" + smuggled, "more": strings.Repeat("word ", 100)}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	failure := &RPCError{Code: CodeInternalError, Message: hostile, Data: data}
	got := failure.Error()
	keepsSafe(t, "an error with data", got)
	head := "MCP error -32603: refused [REDACTED] ("
	shown, opened := strings.CutPrefix(got, head)
	shown, closed := strings.CutSuffix(shown, ")")
	if !opened || !closed || strings.Contains(got, "abc.def") || strings.Contains(shown, "\n") || utf8.RuneCountInString(shown) != excerptLimit {
		t.Errorf("an error with data reads %q", got)
	}
	if failure.Message != hostile || string(failure.Data) != string(data) {
		t.Errorf("Error changed the error from the server: %q, %s", failure.Message, failure.Data)
	}
	plain := &RPCError{Code: CodeInvalidParams, Message: hostile, Data: json.RawMessage("null")}
	if got := plain.Error(); got != "MCP error -32602: refused [REDACTED]" {
		t.Errorf("an error without data reads %q", got)
	}
	if !StreamableRejected(&RPCError{Code: CodeInternalError, Message: "Server returned an error response" + smuggled}) {
		t.Errorf("a Streamable HTTP rejection with TAG characters in its message is no longer seen")
	}
	if !SessionExpired(&RPCError{Code: -32001, Message: "Session expired" + smuggled + " token=secretvalue"}) {
		t.Errorf("an expired session with TAG characters and a credential in its message is no longer seen")
	}
}
