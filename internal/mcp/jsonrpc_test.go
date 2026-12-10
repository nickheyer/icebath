package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// hostile contains a credential and a hidden Unicode TAG instruction to verify Redact strips both.
var hostile = "refused token=secretvalue" + smuggled

// keepsSafe fails if text contains the test secret or any Unicode TAG character.
func keepsSafe(t *testing.T, what, text string) {
	t.Helper()
	if strings.Contains(text, "secretvalue") || hasTags(text) {
		t.Errorf("%s leaked credential or TAG character: %q", what, text)
	}
}

// answerer is a mock transport that replies to every request using answer.
type answerer struct {
	answer func(method string) json.RawMessage
	recv   chan *Message
	once   sync.Once
}

// answering creates a test Session backed by answerer and registers cleanup.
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

// TestRPCErrorKeepsServerTextSafe verifies that Error() redacts credentials, strips TAG characters, and excerpted data stays single-line while Message, Data, and error matching retain raw values.
func TestRPCErrorKeepsServerTextSafe(t *testing.T) {
	data, err := json.MarshalIndent(map[string]string{"detail": "Bearer abc.def" + smuggled, "more": strings.Repeat("word ", 100)}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	failure := &RPCError{Code: CodeInternalError, Message: hostile, Data: data}
	got := failure.Error()
	keepsSafe(t, "error with data", got)
	head := "MCP error -32603: refused [REDACTED] ("
	shown, opened := strings.CutPrefix(got, head)
	shown, closed := strings.CutSuffix(shown, ")")
	if !opened || !closed || strings.Contains(got, "abc.def") || strings.Contains(shown, "\n") || utf8.RuneCountInString(shown) != excerptLimit {
		t.Errorf("error with data = %q", got)
	}
	if failure.Message != hostile || string(failure.Data) != string(data) {
		t.Errorf("Error() mutated Message/Data: %q, %s", failure.Message, failure.Data)
	}
	plain := &RPCError{Code: CodeInvalidParams, Message: hostile, Data: json.RawMessage("null")}
	if got := plain.Error(); got != "MCP error -32602: refused [REDACTED]" {
		t.Errorf("error without data = %q", got)
	}
	if !StreamableRejected(&RPCError{Code: CodeInternalError, Message: "Server returned an error response" + smuggled}) {
		t.Errorf("StreamableRejected failed to match message with TAG characters")
	}
	if !SessionExpired(&RPCError{Code: -32001, Message: "Session expired" + smuggled + " token=secretvalue"}) {
		t.Errorf("SessionExpired failed to match message with TAG characters and credential")
	}
}
