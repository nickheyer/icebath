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

// unreached is a mock transport error with a query credential and TAG characters; shownUnreached is its redacted form.
var (
	unreached      = &url.Error{Op: "Post", URL: home + "/mcp?token=secretvalue", Err: errors.New(hostile)}
	shownUnreached = `Post "` + home + `/mcp?[REDACTED]": refused [REDACTED]`
)

// scripted is a mock transport that replies to requests via answer, injects send errors via fail, and reports ended after close.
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

// session wraps scripted in a test Session and registers cleanup.
func (s *scripted) session(t *testing.T) *Session {
	t.Helper()
	s.recv = make(chan *Message, 8)
	session := NewSession(s, SessionOptions{Name: "srv"})
	t.Cleanup(func() { session.Close() })
	return session
}

// capture redirects the global zerolog logger to a buffer for the duration of the test.
func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out)
	t.Cleanup(func() { log.Logger = was })
	return &out
}

// entries parses JSON log lines from out and fails if any credential or Unicode TAG character leaked.
func entries(t *testing.T, out *bytes.Buffer) []map[string]any {
	t.Helper()
	keepsSafe(t, "log output", out.String())
	var found []map[string]any
	for line := range strings.Lines(out.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		found = append(found, entry)
	}
	return found
}

// withVersion returns an answer function responding to initialize with v and to all other requests with {}.
func withVersion(v string) func(method string) json.RawMessage {
	// json.Marshal handles arbitrary Go strings, including invalid UTF-8.
	quoted, _ := json.Marshal(v)
	return func(method string) json.RawMessage {
		if method != MethodInitialize {
			return json.RawMessage(`{}`)
		}
		return json.RawMessage(`{"protocolVersion":` + string(quoted) + `,"capabilities":{},"serverInfo":{"name":"srv","version":"1"}}`)
	}
}

// TestLoggedKeepsServerTextSafe verifies that server log notifications redact logger names and payloads, map log levels, redact before truncating, and serialize non-string JSON payloads.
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
			t.Errorf("%s: log entries = %v, want level=%s message=%q", c.name, logged, c.level, c.want)
		}
	}
}

// TestSessionFailureKeepsTransportTextSafe verifies that transport errors on session termination are redacted while preserving CodeConnectionClosed and SessionExpired detection.
func TestSessionFailureKeepsTransportTextSafe(t *testing.T) {
	tr := &scripted{ended: unreached}
	s := tr.session(t)
	s.Close()
	want := "MCP error -32000: Connection closed: " + shownUnreached
	if err := s.Err(); err == nil || err.Error() != want || RPCCode(err) != CodeConnectionClosed || !SessionExpired(err) {
		t.Errorf("s.Err() = %v, want %q", err, want)
	}
	if err := s.Ping(context.Background()); err == nil || err.Error() != want {
		t.Errorf("Ping after close = %v, want %q", err, want)
	}
}

// TestUnsupportedVersionShowsAnExcerpt verifies that UnsupportedVersionError formats a redacted excerpt while preserving raw Version.
func TestUnsupportedVersionShowsAnExcerpt(t *testing.T) {
	offered := hostile + "\n" + strings.Repeat("word ", 100)
	_, err := (&scripted{answer: withVersion(offered)}).session(t).Initialize(context.Background())
	refused, ok := errors.AsType[*UnsupportedVersionError](err)
	if !ok || refused.Version != offered {
		t.Fatalf("Initialize error = %v, want UnsupportedVersionError preserving raw Version", err)
	}
	want := "Unsupported protocol version from the server: " + strs.Head("refused [REDACTED] "+strings.TrimSpace(strings.Repeat("word ", 100)), excerptLimit)
	if err.Error() != want {
		t.Errorf("error message = %q, want %q", err.Error(), want)
	}
}

// TestNegotiateLogsFailuresSafely verifies that negotiation fallback logs redacted errors and still completes.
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
			t.Fatalf("%s: Negotiate failed: %v", c.mode, err)
		}
		logged := entries(t, out)
		if len(logged) != len(c.want) {
			t.Fatalf("%s: log entries = %v, want %d entries", c.mode, logged, len(c.want))
		}
		for i, want := range c.want {
			if logged[i]["error"] != want || logged[i]["server"] != "srv" {
				t.Errorf("%s: log entry %d = %v, want error=%q", c.mode, i, logged[i], want)
			}
		}
	}
}

// TestAnswerFailureLogsSafely verifies that server-request response failures log redacted method names and transport errors.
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
		logged[0]["message"] != "MCP response to server failed" {
		t.Errorf("log entries = %v", logged)
	}
}
