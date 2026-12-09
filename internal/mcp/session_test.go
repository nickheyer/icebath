package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// unreached is a transport failure with a credential in the address that a redirect chose and an instruction in TAG characters in its
// reason, and shownUnreached is the text that Redact makes of it
var (
	unreached      = &url.Error{Op: "Post", URL: home + "/mcp?token=secretvalue", Err: errors.New(hostile)}
	shownUnreached = `Post "` + home + `/mcp?[REDACTED]": refused [REDACTED]`
)

// scripted is a transport that answers each request with the result that answer gives for its method, refuses to send a message when
// fail gives an error for it, and ends with the error in ended once it is closed
type scripted struct {
	answer func(method string) json.RawMessage
	fail   func(msg *Message) error
	ended  error
	recv   chan *Message
	once   sync.Once
}

func (s *scripted) Send(_ context.Context, msg *Message) error {
	if s.fail != nil {
		if err := s.fail(msg); err != nil {
			return err
		}
	}
	if msg.IsRequest() && s.answer != nil {
		s.recv <- &Message{JSONRPC: "2.0", ID: msg.ID, Result: s.answer(msg.Method)}
	}
	return nil
}

func (s *scripted) Receive() <-chan *Message { return s.recv }

func (s *scripted) Err() error { return s.ended }

func (s *scripted) Close() error {
	s.once.Do(func() { close(s.recv) })
	return nil
}

func (s *scripted) Label() string { return "test" }

// session returns a session over the scripted transport, closed when the test ends
func (s *scripted) session(t *testing.T) *Session {
	t.Helper()
	s.recv = make(chan *Message, 8)
	session := NewSession(s, SessionOptions{Name: "srv"})
	t.Cleanup(func() { session.Close() })
	return session
}

// capture sends the log to a buffer until the test ends
func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out)
	t.Cleanup(func() { log.Logger = was })
	return &out
}

// entries returns the log entries in the buffer, each decoded from its JSON line, and fails the test when the log shows the credential
// in hostile or a TAG character
func entries(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	keepsSafe(t, "the log", out.String())
	var found []map[string]any
	for line := range strings.Lines(out.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("the log line %q is not JSON: %v", line, err)
		}
		found = append(found, entry)
	}
	return found
}

// withVersion answers initialize with the protocol version given, and every other request with an empty object
func withVersion(v string) func(method string) json.RawMessage {
	// A Go string always encodes, invalid UTF-8 included
	quoted, _ := json.Marshal(v)
	return func(method string) json.RawMessage {
		if method != MethodInitialize {
			return json.RawMessage(`{}`)
		}
		return json.RawMessage(`{"protocolVersion":` + string(quoted) + `,"capabilities":{},"serverInfo":{"name":"srv","version":"1"}}`)
	}
}

// TestLoggedKeepsServerTextSafe checks the log line for a server log notification: the message and the logger name lose the credential
// and the TAG characters, the level maps, a long message is cut after Redact so a private key across the cut is masked whole, and data
// that is not a string shows as its JSON.
func TestLoggedKeepsServerTextSafe(t *testing.T) {
	out := capture(t)
	s := &Session{opts: SessionOptions{Name: "srv"}}
	material := strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASCMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n", 40)
	for _, c := range []struct {
		name   string
		params map[string]any
		level  string
		want   string
	}{
		{"a long message", map[string]any{"level": "warning", "logger": "worker" + smuggled + " token=secretvalue", "data": hostile + " " +
			strings.Repeat("word ", 600)}, "warn", "MCP server log [srv/worker [REDACTED]]: " +
			strs.Head("refused [REDACTED] "+strings.Repeat("word ", 600), logCap) + "... [truncated]"},
		{"a private key past the cut", map[string]any{"level": "error", "data": "start\n-----BEGIN PRIVATE KEY-----\n" + material +
			"-----END PRIVATE KEY-----\n" + hostile}, "error", "MCP server log [srv]: start\n[REDACTED PRIVATE KEY]\nrefused [REDACTED]"},
		{"data in JSON", map[string]any{"data": map[string]any{"detail": hostile}}, "info", `MCP server log [srv]: {"detail":"refused [REDACTED]"}`},
	} {
		raw, err := json.Marshal(c.params)
		if err != nil {
			t.Fatal(err)
		}
		out.Reset()
		s.notified(&Message{JSONRPC: "2.0", Method: MethodLoggingMessage, Params: raw})
		logged := entries(t, out)
		if len(logged) != 1 || logged[0]["level"] != c.level || logged[0]["message"] != c.want {
			t.Errorf("%s: the log has %v, want one %s entry with %q", c.name, logged, c.level, c.want)
		}
	}
}

// TestSessionFailureKeepsTransportTextSafe checks that the failure of a session whose transport ended with an error shows the error
// through Redact, both from Err and for a request made after the end, and still reads as a closed connection.
func TestSessionFailureKeepsTransportTextSafe(t *testing.T) {
	tr := &scripted{ended: unreached}
	s := tr.session(t)
	s.Close()
	want := "MCP error -32000: Connection closed: " + shownUnreached
	if err := s.Err(); err == nil || err.Error() != want || RPCCode(err) != CodeConnectionClosed || !SessionExpired(err) {
		t.Errorf("the ended session fails with %v, want %q", err, want)
	}
	if err := s.Ping(context.Background()); err == nil || err.Error() != want {
		t.Errorf("a request after the end fails with %v, want %q", err, want)
	}
}

// TestUnsupportedVersionShowsAnExcerpt checks that a handshake answered with a version this client does not speak is refused with the
// version as an excerpt, while Version keeps what the server sent.
func TestUnsupportedVersionShowsAnExcerpt(t *testing.T) {
	offered := hostile + "\n" + strings.Repeat("word ", 100)
	_, err := (&scripted{answer: withVersion(offered)}).session(t).Initialize(context.Background())
	refused, ok := errors.AsType[*UnsupportedVersionError](err)
	if !ok || refused.Version != offered {
		t.Fatalf("the handshake ends with %v, want an UnsupportedVersionError that keeps the version", err)
	}
	want := "Unsupported protocol version from the server: " + strs.Head("refused [REDACTED] "+strings.TrimSpace(strings.Repeat("word ", 100)), excerptLimit)
	if err.Error() != want {
		t.Errorf("the refusal reads %q, want %q", err.Error(), want)
	}
}

// TestNegotiateLogsFailuresSafely checks the two log lines of a negotiation that falls back: the failure of the first step and the
// failure of server/discover after an unsupported version both show without the credential and the TAG characters, and the negotiation
// still completes.
func TestNegotiateLogsFailuresSafely(t *testing.T) {
	discoverFails := func(msg *Message) error {
		if msg.Method == MethodDiscover {
			return unreached
		}
		return nil
	}
	for _, c := range []struct {
		mode, version string
		want          []string
	}{
		{ModeStateless, HandshakeVersion, []string{shownUnreached}},
		{ModeAuto, hostile, []string{"Unsupported protocol version from the server: refused [REDACTED]", shownUnreached}},
	} {
		out := capture(t)
		s := (&scripted{answer: withVersion(c.version), fail: discoverFails}).session(t)
		if _, err := s.Negotiate(context.Background(), c.mode, time.Minute); err != nil {
			t.Fatalf("%s: the negotiation fails with %v", c.mode, err)
		}
		logged := entries(t, out)
		if len(logged) != len(c.want) {
			t.Fatalf("%s: the log has %v, want %d entries", c.mode, logged, len(c.want))
		}
		for i, want := range c.want {
			if logged[i]["error"] != want || logged[i]["server"] != "srv" {
				t.Errorf("%s: log entry %d is %v, want the error %q", c.mode, i, logged[i], want)
			}
		}
	}
}

// TestAnswerFailureLogsSafely checks the log line when the answer to a server request cannot be sent: the method that the server chose and
// the transport failure both show without the credential and the TAG characters.
func TestAnswerFailureLogsSafely(t *testing.T) {
	out := capture(t)
	s := (&scripted{fail: func(msg *Message) error {
		if msg.IsResponse() {
			return unreached
		}
		return nil
	}}).session(t)
	s.answer(context.Background(), &Message{JSONRPC: "2.0", ID: json.RawMessage(`7`), Method: "tools/run" + smuggled + " token=secretvalue"})
	logged := entries(t, out)
	if len(logged) != 1 || logged[0]["method"] != "tools/run [REDACTED]" || logged[0]["error"] != shownUnreached ||
		logged[0]["message"] != "MCP answer to the server failed" {
		t.Errorf("the log has %v", logged)
	}
}
