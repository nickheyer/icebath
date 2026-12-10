package peers

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// dangerous reports whether text contains an escape sequence or control character other than tab or newline.
func dangerous(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 && r != '\t' && r != '\n' || r >= 0x7f && r <= 0x9f })
}

// answering starts a test HTTP server returning status, headers, and body.
func answering(t *testing.T, status int, headers map[string]string, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for key, value := range headers {
			w.Header().Set(key, value)
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// failed executes an Exchange against base and returns the resulting Failure.
func failed(t *testing.T, base string) *Failure {
	t.Helper()
	var out map[string]any
	err := Exchange(t.Context(), base, Call{Path: "/v1/runs/run_1", Name: "Peer spark", Env: func(string) string { return "" }}, &out)
	failure, ok := errors.AsType[*Failure](err)
	if !ok {
		t.Fatalf("Exchange returned %v, want *Failure", err)
	}
	return failure
}

// TestRefusalsShowPeerTextSafely verifies that error messages, codes, non-JSON bodies, and redirect URLs from peers are sanitized.
func TestRefusalsShowPeerTextSafely(t *testing.T) {
	for _, c := range []struct {
		name, body, message, code string
		status                    int
		headers                   map[string]string
	}{
		{name: "JSON message", status: 500, body: `{"error": {"message": "nope\u001b[2J\u0007", "code": "busy\u001b[1m"}}`, message: "nope",
			code: "busy"},
		{name: "plain text", status: 502, body: "\x1b[2Jnot-json\x07\r\nat all", message: "not-json at all"},
		{name: "JSON with no message", status: 500, body: `{"ok": false}`, message: `{"ok": false}`},
		{name: "web page", status: 502, body: "<html><body>\x1b[2JBad gateway</body></html>", message: ""},
		{name: "redirect", status: 302, headers: map[string]string{"Location": "http://other.example/\u009b2Jpath"},
			message: "Peer redirects to http://other.example/path. Configure that URL directly."},
	} {
		failure := failed(t, answering(t, c.status, c.headers, c.body))
		if failure.Message != c.message || failure.Code != c.code || failure.Status != c.status {
			t.Errorf("%s: got message %q, code %q, status %d", c.name, failure.Message, failure.Code, failure.Status)
		}
		if said := failure.Error(); dangerous(said) || !strings.HasPrefix(said, "Peer spark ") {
			t.Errorf("%s: Failure.Error() = %q", c.name, said)
		}
	}
}

// TestAnswersShowPeerTextSafely verifies that non-JSON 200 responses and malformed status lines are sanitized.
func TestAnswersShowPeerTextSafely(t *testing.T) {
	said := failed(t, answering(t, 200, nil, "\x1b[2Jnot-json\x07")).Error()
	if dangerous(said) || !strings.Contains(said, "not-json") {
		t.Errorf("non-JSON response error = %q", said)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		conn.Write([]byte("XTTP/1.1 \x1b]2;PWNED\x07\x1b[2J 200 OK\r\n\r\n"))
	}()
	failure := failed(t, "http://"+listener.Addr().String())
	if said := failure.Error(); failure.Status != 0 || dangerous(said) || strings.Contains(said, "PWNED\x07") {
		t.Errorf("malformed status line error = %q", said)
	}
}
